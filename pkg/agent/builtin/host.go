package builtin

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
)

const (
	defaultMaxConcurrentTurns = 4
	defaultTurnTimeout        = 600 * time.Second
)

// Config wires the host's collaborator seams.
type Config struct {
	Agents   AgentSource
	Models   ChatModelResolver
	Tools    execution.Resolver
	Observer usage.InteractionObserver
	// RetireDefinition claims old permissions and, when the builtin runtime
	// leaves service, its runs. External work belongs in the returned cleanup.
	RetireDefinition func(agentID string, removed bool) agent.DefinitionCleanup
}

// Host is the generic ADK host. One instance serves every builtin agent:
// definitions are materialized lazily and cached keyed by agent id +
// canonical definition, so a definition update re-materializes on the next turn while
// in-flight turns drain on the old graph.
type Host struct {
	ctx              context.Context
	cancel           context.CancelFunc
	closed           bool
	tracked          bool
	versions         map[string]DefinitionVersion
	work             sync.WaitGroup
	closeOnce        sync.Once
	closeDone        chan struct{}
	agents           AgentSource
	models           ChatModelResolver
	tools            execution.Resolver
	observer         usage.InteractionObserver
	retireDefinition func(string, bool) agent.DefinitionCleanup

	mu       sync.Mutex
	entries  map[string]*hostEntry
	active   map[string]int
	builds   map[buildKey]*graphBuild
	sessions *sessionStore
	// checkpoints and permissions carry suspended interactive turns (§5.7.7).
	// Both are in-memory with the same restart-loss semantics as sessions.
	checkpoints *memCheckPointStore
	permissions *permissionRegistry
	// activity tracks in-flight ADK turns so an operator can force-cancel or
	// gracefully stop a running (or stuck) turn (agents-control-plane.md §10).
	activity *activityRegistry
}

type hostEntry struct {
	connectorVersion string
	version          DefinitionVersion
	runner           *adk.Runner
	topologyKind     string
	bufferDeltas     bool
	buildAt          time.Time
}

func NewHost(cfg Config) *Host {
	ctx, cancel := context.WithCancel(context.Background())
	return &Host{
		ctx:              ctx,
		cancel:           cancel,
		versions:         map[string]DefinitionVersion{},
		closeDone:        make(chan struct{}),
		agents:           cfg.Agents,
		models:           cfg.Models,
		tools:            cfg.Tools,
		observer:         cfg.Observer,
		retireDefinition: cfg.RetireDefinition,
		entries:          map[string]*hostEntry{},
		active:           map[string]int{},
		builds:           map[buildKey]*graphBuild{},
		sessions:         newSessionStore(),
		checkpoints:      newMemCheckPointStore(),
		permissions:      newPermissionRegistry(),
		activity:         newActivityRegistry(),
	}
}

// EntryState is the workspace-facing materialization view of one agent.
type EntryState struct {
	Materialized   bool      `json:"materialized"`
	MaterializedAt time.Time `json:"materialized_at,omitzero"`
	TopologyKind   string    `json:"topology_kind,omitempty"`
	InflightTurns  int       `json:"inflight_turns"`
	LiveSessions   int       `json:"live_sessions"`
}

// State reports the materialization/runtime state for the workspace view.
func (h *Host) State(agentID string) EntryState {
	if h == nil {
		return EntryState{}
	}
	h.mu.Lock()
	entry := h.entries[agentID]
	active := h.active[agentID]
	h.mu.Unlock()
	state := EntryState{InflightTurns: active, LiveSessions: h.sessions.sessionCount(agentID)}
	if entry != nil {
		state.Materialized = true
		state.MaterializedAt = entry.buildAt
		state.TopologyKind = entry.topologyKind
	}
	return state
}

// StoreContinuationCursor attaches common event-ordering state to a pending
// permission checkpoint. It fails closed if the checkpoint identity no longer
// exists or belongs to another Agent/run.
func (h *Host) StoreContinuationCursor(agentID, requestID string, cursor ContinuationCursor) bool {
	if h == nil || h.permissions == nil {
		return false
	}
	return h.permissions.storeCursor(agentID, requestID, cursor)
}

// LoadContinuationCursor checks the trusted caller before returning run identity.
func (h *Host) LoadContinuationCursor(ctx context.Context, a agent.Agent, requestID string) (ContinuationCursor, bool) {
	p, ok := h.permissions.lookup(a.ID, requestID, agent.ClientScope(ctx, a))
	if !ok || p.version != Version(a) || p.eventCursor.RunID == "" {
		return ContinuationCursor{}, false
	}
	return p.eventCursor, true
}

// RuntimeView is the /admin/builtin/runtime payload: per-agent
// materialization state plus the suspended interactive turns awaiting a
// decision.
type RuntimeView struct {
	Agents             map[string]EntryState   `json:"agents"`
	PendingPermissions []PendingPermissionView `json:"pending_permissions"`
	InFlight           []InFlightTurnView      `json:"in_flight"`
}

// Runtime reports the host-wide runtime view for the Admin API.
func (h *Host) Runtime() RuntimeView {
	view := RuntimeView{Agents: map[string]EntryState{}, PendingPermissions: []PendingPermissionView{}, InFlight: []InFlightTurnView{}}
	if h == nil {
		return view
	}
	view.InFlight = h.activity.list()
	h.mu.Lock()
	ids := make([]string, 0, len(h.entries))
	for id := range h.active {
		if h.entries[id] == nil {
			ids = append(ids, id)
		}
	}
	for id := range h.entries {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		view.Agents[id] = h.State(id)
	}
	pending := h.permissions.list()
	slices.SortFunc(pending, func(a, b PendingPermissionView) int {
		return strings.Compare(a.RequestID, b.RequestID)
	})
	view.PendingPermissions = pending
	return view
}

// ListInFlight reports the running turns for the Admin API.
func (h *Host) ListInFlight() []InFlightTurnView {
	if h == nil {
		return []InFlightTurnView{}
	}
	return h.activity.list()
}

// CancelTurn requests cancellation of the running turn for (agentID,
// sessionID). Overlapping generations require CancelRun. Force aborts immediately;
// graceful stops after the current model/tool step, escalating to force after
// a grace period. The cancelled turn's own SSE stream emits a done event with
// stop_reason "cancelled"; a discarded (uncommitted) partial exchange leaves
// the session history untouched.
func (h *Host) CancelTurn(agentID, sessionID string, mode CancelMode) (bool, error) {
	if h == nil {
		return false, fmt.Errorf("builtin host is not configured")
	}
	return h.activity.cancel(agentID, sessionID, mode), nil
}

// CancelRun targets the exact logical run id used by the common Agent API.
func (h *Host) CancelRun(agentID, runID string, mode CancelMode) (bool, error) {
	if h == nil {
		return false, fmt.Errorf("builtin host is not configured")
	}
	return h.activity.cancelRun(agentID, runID, mode), nil
}

// ExpirePermission discards one opaque suspended checkpoint fail-closed.
func (h *Host) ExpirePermission(agentID, requestID string) bool {
	if h == nil || h.permissions == nil {
		return false
	}
	p, ok := h.permissions.take(agentID, requestID, nil)
	if !ok {
		return false
	}
	_ = h.checkpoints.Delete(context.Background(), p.checkpointID)
	h.sessions.unpin(p)
	h.recordPermissionExpiry(p)
	return true
}
