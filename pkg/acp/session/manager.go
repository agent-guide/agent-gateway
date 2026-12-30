package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/acp"
	acptransport "github.com/agent-guide/agent-gateway/pkg/acp/transport"
	"go.uber.org/zap"
)

const defaultJanitorInterval = 30 * time.Second

// ErrInvalidRequest marks a client-correctable problem with a session or
// transcript request (a disabled service, a cwd outside allowed_roots, or a
// missing session id). Callers map it to HTTP 400; service-not-found maps to
// 404 and unwrapped agent/transport failures map to 502.
var ErrInvalidRequest = errors.New("invalid acp request")

var ErrCapabilityNotSupported = errors.New("ACP capability is not supported")
var ErrCapacityExceeded = errors.New("acp instance capacity exceeded")
var ErrSessionBusy = errors.New("acp session is busy")
var ErrRunNotFound = errors.New("acp run not found")
var ErrRunNotReady = errors.New("acp run cancellation is not ready")
var ErrTurnCancelled = errors.New("acp turn cancelled")
var ErrRuntimeConfigRetired = errors.New("acp runtime config is retired")

type Manager struct {
	active      *ActivityTracker
	permissions *permissionBroker
	runs        *activeRunRegistry

	janitorInterval time.Duration
	notifyObserver  func(string, json.RawMessage)

	mu             sync.Mutex
	instances      map[string]*managedInstance
	pendingWriters map[string]int         // starts and detached writers, by owner
	detached       map[*instance]struct{} // may still hold a native session, even when a replacement covers the slot
	owners         map[string]ownerRuntime

	pool               acp.PoolConfig
	starting           int // reserved writer slots
	closing            int // detached processes still awaiting cleanup
	readers            int // transient session/list and transcript connections
	rejections         uint64
	initializeFailures uint64

	closeOnce sync.Once
	done      chan struct{}
}

type ownerRuntime struct {
	fingerprint string
	sessions    *SessionCapabilities
}

type managedInstance struct {
	instance *instance
	idleTTL  time.Duration
	lastUsed time.Time
	// fingerprint is the config content hash the instance was created under.
	// A turn only reuses an instance whose fingerprint matches the current
	// config, so a config update can never execute on a stale process.
	fingerprint string
	// retired marks an instance whose config fingerprint was retired while a
	// turn was still active. It accepts no new turns and is reaped by the
	// janitor as soon as the in-flight turn drains.
	retired bool
}

func NewManager() *Manager {
	return newManager(acp.PoolConfig{})
}

// NewManagerWithPool starts one gateway-wide pool. Per-Agent defaults are
// already resolved on the Config passed to each configured operation.
func NewManagerWithPool(pool acp.PoolConfig) (*Manager, error) {
	if err := pool.Validate(); err != nil {
		return nil, err
	}
	return newManager(pool), nil
}

func newManager(pool acp.PoolConfig) *Manager {
	m := &Manager{
		pool:            pool.WithDefaults(),
		active:          NewActivityTracker(),
		permissions:     newPermissionBroker(),
		runs:            newActiveRunRegistry(),
		janitorInterval: defaultJanitorInterval,
		instances:       map[string]*managedInstance{},
		owners:          map[string]ownerRuntime{},
		done:            make(chan struct{}),
	}
	go m.janitor()
	return m
}

// Close stops the janitor and tears down every pooled instance, killing the
// underlying agent subprocesses. It is safe to call more than once.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.closeOnce.Do(func() { close(m.done) })
	m.mu.Lock()
	clear(m.owners)
	victims := make([]*instance, 0, len(m.instances))
	for scope, item := range m.instances {
		if item != nil && item.instance != nil {
			victims = append(victims, item.instance)
		}
		delete(m.instances, scope)
	}
	m.unlockAndClose(victims)
}

const scopeSep = "\x00"

// buildScope assembles the pool key. Fields: ownerID, cwd, threadID,
// sessionID, model.
func buildScope(ownerID, cwd, threadID, sessionID, model string) string {
	return strings.Join([]string{ownerID, cwd, threadID, sessionID, model}, scopeSep)
}

// A thread can hold several session addresses. Share the same field
// boundaries for admission, capacity accounting and operator diagnostics.
type poolThread struct{ ownerID, cwd, threadID, model string }

func threadFromScope(scope string) (poolThread, bool) {
	parts := strings.SplitN(scope, scopeSep, 6)
	if len(parts) != 5 {
		return poolThread{}, false
	}
	return poolThread{parts[0], parts[1], parts[2], parts[4]}, true
}

// ScopeOwnerID extracts the Agent owner id encoded as the first segment of a
// pooled-instance scope, or "" if the scope is malformed. It lets callers map a
// PooledInstanceInfo / InFlightTurn back to its owning Agent without exposing
// the scope-encoding format.
func ScopeOwnerID(scope string) string {
	thread, _ := threadFromScope(scope)
	return thread.ownerID
}

// ScopeThreadID returns the exact pool thread identifier accepted by CloseThread.
// AgentRoute threads are namespaced by the authenticated client scope.
func ScopeThreadID(scope string) string {
	thread, _ := threadFromScope(scope)
	return thread.threadID
}

// CloseScope tears down the pooled instance for an exact scope, returning
// whether one was closed. An in-flight turn on that scope will fail on its next
// request.
func (m *Manager) CloseScope(scope string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	item := m.instances[scope]
	if item == nil || item.instance == nil {
		m.mu.Unlock()
		return false
	}
	delete(m.instances, scope)
	m.unlockAndClose([]*instance{item.instance})
	return true
}

// CloseThread tears down every pooled instance for a service+thread and returns
// the count closed. Intended as an operator escape hatch for a wedged thread.
func (m *Manager) CloseThread(ownerID, threadID string) int {
	if m == nil {
		return 0
	}
	ownerID = strings.TrimSpace(ownerID)
	threadID = strings.TrimSpace(threadID)
	var victims []*instance
	m.mu.Lock()
	for scope, item := range m.instances {
		if item == nil || item.instance == nil {
			delete(m.instances, scope)
			continue
		}
		if thread, ok := threadFromScope(scope); ok && thread.ownerID == ownerID && thread.threadID == threadID {
			victims = append(victims, item.instance)
			delete(m.instances, scope)
		}
	}
	m.unlockAndClose(victims)
	return len(victims)
}

// CloseOwner tears down every pooled instance for an Agent owner and returns
// the count closed.
func (m *Manager) CloseOwner(ownerID string) int {
	if m == nil {
		return 0
	}
	ownerID = strings.TrimSpace(ownerID)
	var victims []*instance
	m.mu.Lock()
	for scope, item := range m.instances {
		if item == nil || item.instance == nil {
			delete(m.instances, scope)
			continue
		}
		if ScopeOwnerID(scope) == ownerID {
			victims = append(victims, item.instance)
			delete(m.instances, scope)
		}
	}
	m.unlockAndClose(victims)
	return len(victims)
}

// RetireOwner retires every pooled instance owned by ownerID whose config
// fingerprint differs from keepFingerprint (an empty keep retires all). Idle
// instances close immediately; an instance with an active turn is marked
// retired so the in-flight turn drains, accepts no further reuse, and is
// reaped by the janitor once idle. It returns the number of instances
// closed or marked.
func (m *Manager) RetireOwner(ownerID, keepFingerprint string) int {
	marked, cleanup := m.RetireOwnerDeferred(ownerID, keepFingerprint)
	cleanup()
	return marked
}

// RetireOwnerDeferred performs the bounded, in-memory part of RetireOwner and
// returns cleanup that closes idle victims outside a caller's coordination
// lock. The state transition takes effect before this method returns.
func (m *Manager) RetireOwnerDeferred(ownerID, keepFingerprint string) (int, func()) {
	if m == nil {
		return 0, func() {}
	}
	ownerID = strings.TrimSpace(ownerID)
	var victims []*instance
	marked := 0
	m.mu.Lock()
	if m.closed() {
		m.mu.Unlock()
		return 0, func() {}
	}
	if m.owners == nil {
		m.owners = map[string]ownerRuntime{}
	}
	// Persist the currently allowed configured-runtime fingerprint. This closes
	// the gap where a request cloned an old config before retirement and would
	// otherwise create and insert a stale instance after this scan completes.
	if keepFingerprint == "" {
		delete(m.owners, ownerID)
	} else if m.owners[ownerID].fingerprint != keepFingerprint {
		m.owners[ownerID] = ownerRuntime{fingerprint: keepFingerprint}
	}
	for scope, item := range m.instances {
		if item == nil || item.instance == nil {
			delete(m.instances, scope)
			continue
		}
		if ScopeOwnerID(scope) != ownerID {
			continue
		}
		if keepFingerprint != "" && item.fingerprint == keepFingerprint && !item.retired {
			continue
		}
		if m.active.IsActive(scope) {
			if !item.retired {
				item.retired = true
				marked++
			}
			continue
		}
		victims = append(victims, item.instance)
		delete(m.instances, scope)
	}
	cleanup := m.trackCleanupLocked(victims, cleanupCoverage{})
	m.mu.Unlock()
	return len(victims) + marked, cleanup
}

// ServeConfiguredTurn executes an Agent-owned ACP runtime from an
// identity-free snapshot. It performs no service-store lookup; ownerID is the
// pool/permission ownership key and is never exposed through the common SPI.
func (m *Manager) ServeConfiguredTurn(ctx context.Context, ownerID string, runtimeCfg Config, req TurnRequest, emit EventSink) error {
	if m == nil {
		return fmt.Errorf("acp runtime manager is not configured")
	}
	cfg, err := ownerRuntimeConfig(runtimeCfg, ownerID)
	if err != nil {
		return err
	}
	return m.serveTurn(ctx, cfg, req, emit, true)
}

func (m *Manager) serveTurn(ctx context.Context, cfg Config, req TurnRequest, emit EventSink, enforceOwnerFingerprint bool) (turnErr error) {
	finish := diagnosticPhase(ctx, "turn", zap.String("session_id", req.SessionID), zap.Bool("fresh_session", req.FreshSession), zap.String("agent_type", cfg.Launcher))
	var diagnosticErr error
	defer func() { finish(errors.Join(turnErr, diagnosticErr)) }()
	req.ThreadID = strings.TrimSpace(req.ThreadID)
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.FreshSession {
		// session/new returns a different wire ID. Never pool its process under
		// the previous session's explicit address.
		req.SessionID = ""
	}
	req.Input = strings.TrimSpace(req.Input)
	if req.ThreadID == "" {
		return fmt.Errorf("thread_id is required")
	}
	if req.Input == "" {
		return fmt.Errorf("input is required")
	}
	var run *activeRun
	if strings.TrimSpace(req.RunID) != "" {
		var runCtx context.Context
		runCtx, run = m.runs.begin(ctx, cfg.OwnerID, strings.TrimSpace(req.RunID), req.SessionID)
		if run == nil {
			return fmt.Errorf("%w: duplicate run_id %q", ErrInvalidRequest, req.RunID)
		}
		ctx = runCtx
		defer m.runs.finish(run)
	}
	cwd, err := cfg.runtimeCWD(req.CWD)
	if err != nil {
		return err
	}
	req.CWD = cwd

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = cfg.DefaultModel
	}
	scope := buildScope(cfg.OwnerID, cwd, req.ThreadID, req.SessionID, model)
	if _, ok := threadFromScope(scope); !ok {
		return fmt.Errorf("%w: ACP pool fields must not contain NUL", ErrInvalidRequest)
	}
	release, err := m.active.begin(scope, activeSessionKey{
		ownerID: cfg.OwnerID, clientScope: req.ClientScope, sessionID: req.SessionID,
	})
	if err != nil {
		return err
	}
	defer release()

	resolved := diagnosticPhase(ctx, "resolve instance")
	inst, err := m.resolveInstanceForOwner(ctx, scope, cfg, req, enforceOwnerFingerprint)
	resolved(err)
	if err != nil {
		return err
	}
	// A long prompt (including an interactive wait) is not idle time.
	// Record the end before releasing activity so the janitor cannot race it.
	defer func() {
		m.mu.Lock()
		if item := m.instances[scope]; item != nil && item.instance == inst {
			item.lastUsed = time.Now().UTC()
		}
		m.mu.Unlock()
	}()
	if run != nil {
		if err := m.runs.bind(ctx, run, inst); err != nil {
			return err
		}
	}
	stopReason, err := inst.prompt(ctx, req, emit)
	if stopReason == "cancelled" {
		diagnosticErr = cancelledDiagnosticError(ctx)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ErrTurnCancelled
		}
		return err
	}
	if emit != nil {
		return emit(TurnEvent{Event: "done", StopReason: stopReason})
	}
	return nil
}

// CancelRun sends native session/cancel to exactly one active logical run and
// cancels that run's context. It never closes a scope, thread, or pool entry.
func (m *Manager) CancelRun(ctx context.Context, ownerID, runID string) error {
	if m == nil || m.runs == nil {
		return ErrRunNotFound
	}
	return m.runs.cancel(ctx, strings.TrimSpace(ownerID), strings.TrimSpace(runID))
}

// RequestCancelRun records fail-closed lifecycle cancellation. Unlike the
// exact CancelRun operation, a pre-bind run accepts the request and is stopped
// by bind before its prompt starts.
func (m *Manager) RequestCancelRun(ctx context.Context, ownerID, runID string) error {
	if m == nil || m.runs == nil {
		return ErrRunNotFound
	}
	return m.runs.requestCancel(ctx, strings.TrimSpace(ownerID), strings.TrimSpace(runID))
}

func (m *Manager) ListActiveRuns(ownerID string) []ActiveRunInfo {
	if m == nil || m.runs == nil {
		return []ActiveRunInfo{}
	}
	return m.runs.list(strings.TrimSpace(ownerID))
}

func (m *Manager) ListConfiguredSessions(ctx context.Context, ownerID string, runtimeCfg Config, req ListSessionsRequest) (ListSessionsResponse, error) {
	if m == nil {
		return ListSessionsResponse{}, fmt.Errorf("acp runtime manager is not configured")
	}
	cfg, err := ownerRuntimeConfig(runtimeCfg, ownerID)
	if err != nil {
		return ListSessionsResponse{}, err
	}
	cwd, err := cfg.runtimeCWD(req.CWD)
	if err != nil {
		return ListSessionsResponse{}, err
	}
	fingerprint, err := configFingerprint(cfg)
	if err != nil {
		return ListSessionsResponse{}, err
	}
	// Keep an omitted filter distinct from the directory used to open the reader.
	if strings.TrimSpace(req.CWD) == "" {
		cfg.CWD = cwd
	} else {
		req.CWD = cwd
	}
	if err := m.reserveReader(cfg.OwnerID, fingerprint, ""); err != nil {
		return ListSessionsResponse{}, err
	}
	defer m.releaseReader()
	result, err := listAgentSessions(ctx, cfg, req, m.sessionObserver(cfg.OwnerID, fingerprint))
	m.recordInitializeError(ctx, err)
	return result, err
}

// ResolvePermission answers one pending interactive permission request. The
// outcome must be the ACP discriminator "selected" (with the chosen option id
// exactly as offered by the agent) or "cancelled".
func (m *Manager) ResolvePermission(decision PermissionDecision) error {
	if m == nil || m.permissions == nil {
		return fmt.Errorf("acp runtime manager is not configured")
	}
	if strings.TrimSpace(decision.RequestID) == "" {
		return fmt.Errorf("request_id is required")
	}
	resp := acptransport.PermissionResponse{Outcome: strings.TrimSpace(decision.Outcome)}
	switch resp.Outcome {
	case acptransport.PermissionOutcomeSelected:
		resp.SelectedOptionID = decision.OptionID
		if resp.SelectedOptionID == "" {
			return fmt.Errorf("option_id is required when outcome is %q", acptransport.PermissionOutcomeSelected)
		}
	case acptransport.PermissionOutcomeCancelled:
	default:
		return fmt.Errorf("unsupported outcome %q (want %q or %q)", decision.Outcome, acptransport.PermissionOutcomeSelected, acptransport.PermissionOutcomeCancelled)
	}
	return m.permissions.resolve(decision.RequestID, resp)
}

// ListPendingPermissions returns the in-flight interactive permission
// requests awaiting a decision.
func (m *Manager) ListPendingPermissions() []PendingPermissionInfo {
	if m == nil || m.permissions == nil {
		return nil
	}
	return m.permissions.list()
}

func (m *Manager) LoadConfiguredTranscript(ctx context.Context, ownerID string, runtimeCfg Config, req TranscriptRequest) (TranscriptResponse, error) {
	if m == nil {
		return TranscriptResponse{}, fmt.Errorf("acp runtime manager is not configured")
	}
	cfg, err := ownerRuntimeConfig(runtimeCfg, ownerID)
	if err != nil {
		return TranscriptResponse{}, err
	}
	cwd, err := cfg.runtimeCWD(req.CWD)
	if err != nil {
		return TranscriptResponse{}, err
	}
	fingerprint, err := configFingerprint(cfg)
	if err != nil {
		return TranscriptResponse{}, err
	}
	req.CWD = cwd
	id := strings.TrimSpace(req.SessionID)
	if id == "" {
		return TranscriptResponse{}, fmt.Errorf("%w: session_id is required", ErrInvalidRequest)
	}
	if err := m.reserveReader(cfg.OwnerID, fingerprint, id); err != nil {
		return TranscriptResponse{}, err
	}
	result, err := func() (TranscriptResponse, error) {
		defer m.releaseReader()
		res, err := loadAgentTranscript(ctx, cfg, req, m.sessionObserver(cfg.OwnerID, fingerprint))
		m.recordInitializeError(ctx, err)
		return res, err
	}()
	if !errors.Is(err, ErrSessionBusy) {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return TranscriptResponse{}, err
	}
	inst, release, err := m.borrowTranscriptInstance(cfg.OwnerID, fingerprint, cwd, id)
	if err != nil {
		return TranscriptResponse{}, err
	}
	defer release()
	replayCtx, cancel := context.WithTimeout(ctx, initializeTimeout)
	defer cancel()
	result, err = replayTranscript(replayCtx, inst.t, inst.agent, inst.sessionID)
	// An interrupted replay may still send history. Never forward those
	// frames to the next prompt on this connection.
	if err != nil && (replayCtx.Err() != nil || errors.Is(err, acptransport.ErrUpdateOverflow)) {
		inst.close()
	}
	return result, err
}

func (m *Manager) ListInFlight() []InFlightTurn {
	if m == nil || m.active == nil {
		return nil
	}
	return m.active.List()
}

// ListInstances returns an operator-facing snapshot of the pooled instances,
// including each instance's cached session metadata, sorted by scope.
func (m *Manager) ListInstances() []PooledInstanceInfo {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	out := make([]PooledInstanceInfo, 0, len(m.instances))
	for scope, item := range m.instances {
		if item == nil || item.instance == nil {
			continue
		}
		out = append(out, PooledInstanceInfo{
			Scope:     scope,
			SessionID: item.instance.sessionID,
			Alive:     item.instance.alive(),
			Active:    m.active.IsActive(scope),
			LastUsed:  item.lastUsed,
			IdleTTL:   item.idleTTL,
			Metadata:  item.instance.meta.snapshot(),
		})
	}
	m.mu.Unlock()
	sort.Slice(out, func(a, b int) bool { return out[a].Scope < out[b].Scope })
	return out
}

// ListOwnerInstances keeps pool-scope encoding inside the ACP runtime while
// exposing the instances owned by one Agent to adapters.
func (m *Manager) ListOwnerInstances(ownerID string) []PooledInstanceInfo {
	ownerID = strings.TrimSpace(ownerID)
	out := make([]PooledInstanceInfo, 0)
	for _, inst := range m.ListInstances() {
		if ScopeOwnerID(inst.Scope) == ownerID {
			out = append(out, inst)
		}
	}
	return out
}

func (m *Manager) resolveInstance(ctx context.Context, scope string, cfg Config, req TurnRequest) (*instance, error) {
	return m.resolveInstanceForOwner(ctx, scope, cfg, req, false)
}

func (m *Manager) resolveInstanceForOwner(ctx context.Context, scope string, cfg Config, req TurnRequest, enforceOwnerFingerprint bool) (*instance, error) {
	fingerprint, err := configFingerprint(cfg)
	if err != nil {
		return nil, err
	}
	var stale []*instance
	// ServeTurn holds the per-scope activity lock for the whole turn, so only one
	// turn resolves a given scope at a time and the janitor skips active scopes;
	// no other goroutine mutates this scope's pool entry while we are here.
	m.mu.Lock()
	if !m.acceptsLocked(cfg.OwnerID, fingerprint, enforceOwnerFingerprint) {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: owner %q", ErrRuntimeConfigRetired, cfg.OwnerID)
	}
	if !req.FreshSession && m.sessionClosingLocked(cfg.OwnerID, req.SessionID, scope) {
		m.mu.Unlock()
		return nil, ErrSessionBusy
	}
	if item := m.instances[scope]; item != nil && item.instance != nil {
		// Reuse only a live instance created under the current config
		// fingerprint, and never when the caller asked for a fresh session.
		// Otherwise evict and tear down the stale/dead/retired instance.
		if item.fingerprint == fingerprint && item.reusable(time.Now()) {
			inst := item.instance
			if !req.FreshSession && inst.clientScope == req.ClientScope {
				item.lastUsed = time.Now().UTC()
				m.mu.Unlock()
				diagnostic(ctx, "instance reused", zap.String("session_id", inst.sessionID))
				return inst, nil
			}
			// The current turn holds activity on this scope. A full pool
			// cannot replace its live writer unless it can be restored.
			if !inst.reloadableBy(req.ClientScope) {
				var full bool
				stale, full = m.reclaimLocked(cfg, "")
				if full {
					return nil, m.rejectLocked(cfg, stale)
				}
			}
		}
		delete(m.instances, scope)
		stale = append(stale, item.instance)
	} else if inst, err := m.adoptSessionInstanceLocked(scope, fingerprint, cfg, req); err != nil {
		m.mu.Unlock()
		return nil, err
	} else if inst != nil {
		m.mu.Unlock()
		diagnostic(ctx, "instance adopted", zap.String("session_id", inst.sessionID))
		return inst, nil
	}
	reclaimed, full := m.reclaimLocked(cfg, req.SessionID)
	stale = append(stale, reclaimed...)
	if full {
		if idle := m.takeIdleSessionLocked(scope, fingerprint, req); idle != nil {
			stale = append(stale, idle)
		}
		if m.atCapacityLocked(cfg) {
			return nil, m.rejectLocked(cfg, stale)
		}
	}
	m.starting++
	m.addPendingWriterLocked(cfg.OwnerID)
	reserved := true
	defer func() {
		if reserved {
			m.mu.Lock()
			m.starting--
			m.releasePendingWriterLocked(cfg.OwnerID)
			m.mu.Unlock()
		}
	}()
	m.unlockAndCloseCovered(stale, cleanupCoverage{global: true, ownerID: cfg.OwnerID})

	var inst *instance
	if len(stale) > 0 && !m.accepts(cfg.OwnerID, fingerprint, enforceOwnerFingerprint) {
		err = fmt.Errorf("%w: owner %q", ErrRuntimeConfigRetired, cfg.OwnerID)
	} else {
		diagnostic(ctx, "instance creating")
		inst, err = newInstance(ctx, cfg, req, m.permissions, m.sessionObserver(cfg.OwnerID, fingerprint), m.notifyObserver)
		m.recordInitializeError(ctx, err)
	}
	m.mu.Lock()
	m.starting--
	m.releasePendingWriterLocked(cfg.OwnerID)
	reserved = false
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if !m.acceptsLocked(cfg.OwnerID, fingerprint, enforceOwnerFingerprint) {
		m.unlockAndClose([]*instance{inst})
		return nil, fmt.Errorf("%w: owner %q", ErrRuntimeConfigRetired, cfg.OwnerID)
	}
	if m.atCapacityLocked(cfg) {
		return nil, m.rejectLocked(cfg, []*instance{inst})
	}
	m.instances[scope] = &managedInstance{instance: inst, idleTTL: cfg.IdleTTL, lastUsed: time.Now().UTC(), fingerprint: fingerprint}
	m.mu.Unlock()
	return inst, nil
}

func (m *Manager) closed() bool {
	select {
	case <-m.done:
		return true
	default:
		return false
	}
}

// Recheck after closing displaced processes outside the pool lock. The
// gateway may have shut down or replaced the Agent while cleanup blocked.
func (m *Manager) accepts(ownerID, fingerprint string, enforceOwnerFingerprint bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acceptsLocked(ownerID, fingerprint, enforceOwnerFingerprint)
}

func (m *Manager) acceptsLocked(ownerID, fingerprint string, enforceOwnerFingerprint bool) bool {
	return !m.closed() && (!enforceOwnerFingerprint || m.ownerFingerprintCurrentLocked(ownerID, fingerprint))
}

func (m *Manager) ownerFingerprintCurrentLocked(ownerID, fingerprint string) bool {
	return fingerprint != "" && m.owners[ownerID].fingerprint == fingerprint
}

// ConfiguredSessionCapabilities reads existing handshake evidence without
// opening an agent. Evidence is scoped to the current Agent generation.
func (m *Manager) ConfiguredSessionCapabilities(ownerID, fingerprint string) (SessionCapabilities, bool) {
	if m == nil {
		return SessionCapabilities{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.owners[ownerID]
	if entry.fingerprint != fingerprint || entry.sessions == nil {
		return SessionCapabilities{}, false
	}
	return *entry.sessions, true
}

func (m *Manager) sessionObserver(ownerID, fingerprint string) func(SessionCapabilities) {
	return func(caps SessionCapabilities) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.ownerFingerprintCurrentLocked(ownerID, fingerprint) {
			entry := m.owners[ownerID]
			entry.sessions = &caps
			m.owners[ownerID] = entry
		}
	}
}

func (i *instance) reloadableBy(clientScope string) bool {
	return i.clientScope == clientScope && i.capabilities.Load && i.sessionID != ""
}

// At capacity a fresh turn or an explicit restore can replace the oldest
// idle process for this exact thread, workspace, model and generation.
// Session ownership stays with the backend. Only adapters advertising load
// can restore the displaced session by its original wire ID.
func (m *Manager) takeIdleSessionLocked(scope, fingerprint string, req TurnRequest) *instance {
	if !req.FreshSession && req.SessionID == "" {
		return nil
	}
	target, ok := threadFromScope(scope)
	if !ok {
		return nil
	}
	var victim *managedInstance
	var key string
	for candidate, item := range m.instances {
		if item == nil || item.instance == nil || item.retired || item.fingerprint != fingerprint {
			continue
		}
		if thread, ok := threadFromScope(candidate); !ok || thread != target || m.active.IsActive(candidate) {
			continue
		}
		if !item.instance.reloadableBy(req.ClientScope) {
			continue
		}
		if victim == nil || item.lastUsed.Before(victim.lastUsed) {
			victim, key = item, candidate
		}
	}
	if victim == nil {
		return nil
	}
	delete(m.instances, key)
	return victim.instance
}

// adoptSessionInstanceLocked moves a live session to its explicit address.
// A caller with a verified client binding may move between thread names.
// Unscoped native calls can only adopt their own thread's initial instance.
func (m *Manager) adoptSessionInstanceLocked(scope string, fingerprint string, cfg Config, req TurnRequest) (*instance, error) {
	if req.FreshSession || req.SessionID == "" {
		return nil, nil
	}
	cwd := strings.TrimSpace(req.CWD)
	if cwd == "" {
		cwd = cfg.CWD
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = cfg.DefaultModel
	}
	var from string
	var item *managedInstance
	now := time.Now()
	if req.ClientScope == "" {
		from = buildScope(cfg.OwnerID, cwd, req.ThreadID, "", model)
		item = m.instances[from]
		if item == nil || item.instance == nil || item.retired || item.fingerprint != fingerprint ||
			item.instance.clientScope != "" || item.instance.sessionID != req.SessionID {
			return nil, nil
		}
		if m.active.IsActive(from) {
			return nil, ErrSessionBusy
		}
		if !item.reusable(now) {
			return nil, nil
		}
	} else {
		// Thread IDs are independently namespaced. Never use a wire session
		// ID alone to select another thread's process.
		for key, candidate := range m.instances {
			if candidate == nil || candidate.instance == nil || candidate.retired || candidate.fingerprint != fingerprint {
				continue
			}
			inst := candidate.instance
			if inst.cfg.OwnerID != cfg.OwnerID || inst.clientScope != req.ClientScope ||
				inst.sessionID != req.SessionID {
				continue
			}
			// A thread-addressed turn has no session ID at admission. Check
			// active ownership before liveness or expiry, and check expiry
			// before workspace/model matching so expired writers are reaped.
			if m.active.IsActive(key) {
				return nil, ErrSessionBusy
			}
			if !candidate.reusable(now) {
				continue
			}
			if item != nil {
				return nil, ErrSessionBusy
			}
			if inst.cwd != cwd || inst.model != model {
				return nil, fmt.Errorf("%w: session workspace or model differs from the live writer", ErrInvalidRequest)
			}
			from, item = key, candidate
		}
		if item == nil {
			return nil, nil
		}
	}
	if !m.rebindLocked(from, scope) {
		return nil, nil
	}
	return item.instance, nil
}

// rebindLocked moves a pooled instance from one scope key to another. It is a
// no-op (returning false) when the scopes are equal, the source is absent, or
// the destination is already occupied. The caller must hold m.mu.
func (m *Manager) rebindLocked(fromScope, toScope string) bool {
	if fromScope == toScope {
		return false
	}
	item := m.instances[fromScope]
	if item == nil || item.instance == nil {
		return false
	}
	if existing := m.instances[toScope]; existing != nil && existing.instance != nil {
		return false
	}
	delete(m.instances, fromScope)
	item.lastUsed = time.Now().UTC()
	m.instances[toScope] = item
	return true
}

func (m *Manager) janitor() {
	ticker := time.NewTicker(m.janitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-ticker.C:
			m.reapIdle(time.Now().UTC())
		}
	}
}

// reapIdle tears down pooled instances that are idle beyond their IdleTTL or
// whose process has already exited. Instances with an active turn are left
// alone; the active turn owns them until it releases the scope.
func (m *Manager) reapIdle(now time.Time) {
	m.mu.Lock()
	victims := m.collectIdleLocked("", "", now)
	m.unlockAndClose(victims)
}

// Empty owner and session filters select all pools for the periodic janitor.
func (m *Manager) collectIdleLocked(ownerID, sessionID string, now time.Time) []*instance {
	var victims []*instance
	for scope, item := range m.instances {
		if item == nil || item.instance == nil {
			delete(m.instances, scope)
			continue
		}
		if ownerID != "" && item.instance.cfg.OwnerID != ownerID {
			continue
		}
		if sessionID != "" && item.instance.sessionID != sessionID {
			continue
		}
		if !shouldReap(now, item.lastUsed, item.idleTTL, item.instance.alive(), m.active.IsActive(scope), item.retired) {
			continue
		}
		victims = append(victims, item.instance)
		delete(m.instances, scope)
	}
	return victims
}

func closeInstances(victims []*instance) {
	// Drain unrelated adapters concurrently so their pipe timeouts do not add up.
	var wg sync.WaitGroup
	for _, inst := range victims {
		wg.Go(inst.close)
	}
	wg.Wait()
}

// reusable checks the idle interval preceding the turn taking the scope.
func (item *managedInstance) reusable(now time.Time) bool {
	return !shouldReap(now, item.lastUsed, item.idleTTL, item.instance.alive(), false, item.retired)
}

// shouldReap reports whether a pooled instance can be torn down. An instance
// with an active turn is never reaped. A dead transport is always reaped, and
// so is an instance retired by a config-fingerprint change once its in-flight
// turn has drained. A live, idle instance is otherwise reaped only when
// idleTTL > 0 and it has been idle for longer than idleTTL.
func shouldReap(now, lastUsed time.Time, idleTTL time.Duration, alive, active, retired bool) bool {
	if active {
		return false
	}
	if !alive || retired {
		return true
	}
	if idleTTL <= 0 {
		return false
	}
	return now.Sub(lastUsed) > idleTTL
}

type InFlightTurn struct {
	Scope string `json:"scope"`
}

// During session/load the process is not in the pool yet. Reserve the
// authenticated session independently of its destination thread so another
// continuation cannot start a second writer during that window.
type activeSessionKey struct {
	ownerID, clientScope, sessionID string
}

type ActivityTracker struct {
	mu       sync.Mutex
	active   map[string]struct{}
	sessions map[activeSessionKey]struct{}
}

func NewActivityTracker() *ActivityTracker {
	return &ActivityTracker{
		active:   map[string]struct{}{},
		sessions: map[activeSessionKey]struct{}{},
	}
}

func (t *ActivityTracker) Begin(scope string) (func(), error) {
	return t.begin(scope, activeSessionKey{})
}

func (t *ActivityTracker) begin(scope string, session activeSessionKey) (func(), error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return nil, fmt.Errorf("scope is required")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.active[scope]; exists {
		return nil, ErrSessionBusy
	}
	owned := session.clientScope != "" && session.sessionID != ""
	if owned {
		if _, exists := t.sessions[session]; exists {
			return nil, ErrSessionBusy
		}
		t.sessions[session] = struct{}{}
	}
	t.active[scope] = struct{}{}
	return func() {
		t.mu.Lock()
		delete(t.active, scope)
		if owned {
			delete(t.sessions, session)
		}
		t.mu.Unlock()
	}, nil
}

func (t *ActivityTracker) IsActive(scope string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.active[strings.TrimSpace(scope)]
	return ok
}

func (t *ActivityTracker) List() []InFlightTurn {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]InFlightTurn, 0, len(t.active))
	for scope := range t.active {
		out = append(out, InFlightTurn{Scope: scope})
	}
	return out
}
