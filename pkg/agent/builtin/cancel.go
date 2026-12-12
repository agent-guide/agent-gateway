package builtin

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"
)

// CancelMode selects how an operator-requested cancel stops a running turn.
// It answers the "forced-cancel for stuck turns" question in
// docs/design/agents-control-plane.md §10 by adopting the ADK Runner cancel
// primitive (eino-reuse.md §5) for the builtin host.
type CancelMode string

const (
	// CancelModeForce aborts the turn immediately (adk.CancelImmediate): the
	// in-flight model or tool step is abandoned and the turn ends now. This is
	// the default and the answer for stuck turns.
	CancelModeForce CancelMode = "force"
	// CancelModeGraceful stops after the current model or tool step completes
	// (the adk safe-points CancelAfterChatModel|CancelAfterToolCalls),
	// propagating those safe-points through nested agents and escalating to
	// force if none is reached within cancelGracePeriod.
	CancelModeGraceful CancelMode = "graceful"
)

// cancelGracePeriod bounds a graceful cancel before it escalates to immediate,
// so a graceful cancel of a genuinely stuck turn still terminates.
const cancelGracePeriod = 30 * time.Second

// ParseCancelMode normalizes an operator-supplied mode; empty defaults to
// force. An unknown mode is a client-correctable error.
func ParseCancelMode(s string) (CancelMode, error) {
	switch CancelMode(strings.TrimSpace(s)) {
	case "", CancelModeForce:
		return CancelModeForce, nil
	case CancelModeGraceful:
		return CancelModeGraceful, nil
	default:
		return "", fmt.Errorf("%w: cancel mode must be %q or %q", ErrInvalidRequest, CancelModeForce, CancelModeGraceful)
	}
}

// options maps the mode onto the ADK cancel options.
func (m CancelMode) options() []adk.AgentCancelOption {
	if m == CancelModeGraceful {
		return []adk.AgentCancelOption{
			adk.WithAgentCancelMode(adk.CancelAfterChatModel | adk.CancelAfterToolCalls),
			adk.WithAgentCancelTimeout(cancelGracePeriod),
			adk.WithRecursive(),
		}
	}
	return []adk.AgentCancelOption{adk.WithAgentCancelMode(adk.CancelImmediate), adk.WithRecursive()}
}

// inflightTurn includes session waiting and graph construction. The registry
// mutex serializes cancellation with handing the run over to the ADK.
type inflightTurn struct {
	agentID            string
	sessionID          string
	runID              string
	requestID          string
	operation          string // "turn" or "resume"
	topologyKind       string
	startedAt          time.Time
	stopPreparation    context.CancelFunc
	cancelledBeforeRun bool
	cancel             adk.AgentCancelFunc
}

// InFlightTurnView is the admin view of one running turn.
type InFlightTurnView struct {
	AgentID      string    `json:"agent_id"`
	SessionID    string    `json:"session_id"`
	RunID        string    `json:"run_id"`
	RequestID    string    `json:"request_id,omitempty"`
	Operation    string    `json:"operation"`
	TopologyKind string    `json:"topology_kind,omitempty"`
	StartedAt    time.Time `json:"started_at"`
}

// A retired graph can drain while its replacement starts a new conversation
// with the same session ID. Keep the cancellation handles distinct by run.
type activityKey struct{ agentID, runID string }

type activityRegistry struct {
	mu    sync.Mutex
	turns map[activityKey]*inflightTurn
}

func newActivityRegistry() *activityRegistry {
	return &activityRegistry{turns: make(map[activityKey]*inflightTurn)}
}

func (r *activityRegistry) register(t *inflightTurn) {
	r.mu.Lock()
	r.turns[activityKey{t.agentID, t.runID}] = t
	r.mu.Unlock()
}

func (r *activityRegistry) startRunner(t *inflightTurn, cancel adk.AgentCancelFunc) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.cancelledBeforeRun {
		return false
	}
	t.stopPreparation = nil
	t.cancel = cancel
	return true
}

func (r *activityRegistry) deregister(t *inflightTurn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := activityKey{t.agentID, t.runID}
	if r.turns[key] == t {
		delete(r.turns, key)
	}
	return t.cancelledBeforeRun
}

func (r *activityRegistry) list() []InFlightTurnView {
	r.mu.Lock()
	out := make([]InFlightTurnView, 0, len(r.turns))
	for _, t := range r.turns {
		out = append(out, InFlightTurnView{
			AgentID:      t.agentID,
			SessionID:    t.sessionID,
			RunID:        t.runID,
			RequestID:    t.requestID,
			Operation:    t.operation,
			TopologyKind: t.topologyKind,
			StartedAt:    t.startedAt,
		})
	}
	r.mu.Unlock()
	slices.SortFunc(out, func(a, b InFlightTurnView) int {
		if c := strings.Compare(a.AgentID, b.AgentID); c != 0 {
			return c
		}
		if c := strings.Compare(a.SessionID, b.SessionID); c != 0 {
			return c
		}
		return strings.Compare(a.RunID, b.RunID)
	})
	return out
}

// Session-only callers cannot disambiguate overlapping runtime generations.
func (r *activityRegistry) cancel(agentID, sessionID string, mode CancelMode) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	var match *inflightTurn
	for _, t := range r.turns {
		if t.agentID == agentID && t.sessionID == sessionID {
			if match != nil {
				return false
			}
			match = t
		}
	}
	return match.requestCancel(mode)
}

func (r *activityRegistry) cancelRun(agentID, runID string, mode CancelMode) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns[activityKey{agentID, runID}].requestCancel(mode)
}

// ADK commits the request without waiting for teardown. Keep the registration
// stable until it reports whether cancellation contributed to this run.
func (t *inflightTurn) requestCancel(mode CancelMode) bool {
	if t == nil || t.cancelledBeforeRun {
		return false
	}
	if t.stopPreparation != nil {
		// No model or tool step needs to drain, even for graceful cancellation.
		t.cancelledBeforeRun = true
		t.stopPreparation()
		return true
	}
	_, contributed := t.cancel(mode.options()...)
	return contributed
}
