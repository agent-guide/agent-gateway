package builtin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/pkg/agent"
)

// Host defaults for the HITL permission policy (§5.7.7); definition values
// override them.
const (
	defaultPermissionTimeout = 600 * time.Second
	defaultMaxPending        = 32
)

// permissionInterruptInfo is the user-facing payload the approval gate
// attaches to its interrupt. It travels inside the checkpoint (gob), so the
// type is registered for serialization.
type permissionInterruptInfo struct {
	CallID      string
	ConnectorID string
	ToolName    string
	Arguments   string
}

// permissionDecision is the per-call resume payload. It is delivered
// in-process through ResumeParams.Targets and never serialized.
type permissionDecision struct {
	Allow bool
	call  pendingCall
	used  atomic.Bool
}

func init() {
	schema.RegisterName[*permissionInterruptInfo]("agw_builtin_permission_interrupt")
}

// deniedToolResult is what the model sees for a refused call: a plain tool
// result, not an error, so the turn continues with the refusal on record.
func deniedToolResult(toolName string) string {
	return fmt.Sprintf("Tool %q execution was denied by the operator. Do not retry it; continue without its result.", toolName)
}

// checkPermission runs at the shared connector lease, before observation.
// One decision is valid for exactly the approved call, even if a custom
// factory invokes the lease more than once from the same ADK tool context.
func checkPermission(ctx context.Context, connectorID, toolName, arguments string) (bool, error) {
	id := compose.GetToolCallID(ctx)
	if id == "" {
		return false, fmt.Errorf("%w: interactive tool requires ADK call context", ErrInvalidRequest)
	}
	resuming, hasData, decision := compose.GetResumeContext[*permissionDecision](ctx)
	if !resuming {
		return false, compose.Interrupt(ctx, &permissionInterruptInfo{CallID: id, ConnectorID: connectorID, ToolName: toolName, Arguments: arguments})
	}
	if !hasData || decision == nil || !decision.Allow {
		return false, nil
	}
	call := decision.call
	if call.CallID != id || call.ConnectorID != connectorID || call.ToolName != toolName || call.Arguments != arguments || !decision.used.CompareAndSwap(false, true) {
		return false, fmt.Errorf("%w: permission does not match tool call", ErrInvalidRequest)
	}
	return true, nil
}

// AllowedActions checks the same decision rules before a broker claim and
// when a direct Host caller resumes a checkpoint. Missing actions are denied.
func (p TurnPermission) AllowedActions(known map[string]struct{}) (map[string]bool, error) {
	if p.Outcome != "" && (p.Outcome != "cancel" || len(p.Decisions) > 0) {
		return nil, fmt.Errorf("%w: invalid permission outcome", ErrInvalidRequest)
	}
	allowed := make(map[string]bool, len(p.Decisions))
	for _, d := range p.Decisions {
		if _, ok := known[d.ActionID]; !ok || d.ActionID == "" {
			return nil, fmt.Errorf("%w: unknown permission action", ErrInvalidRequest)
		}
		if _, dup := allowed[d.ActionID]; dup || d.Outcome != "allow" && d.Outcome != "deny" {
			return nil, fmt.Errorf("%w: invalid permission decision", ErrInvalidRequest)
		}
		allowed[d.ActionID] = d.Outcome == "allow"
	}
	return allowed, nil
}

func (p *pendingPermission) resumeTargets(perm *TurnPermission) (map[string]any, error) {
	known := make(map[string]struct{}, len(p.calls))
	for _, c := range p.calls {
		known[c.ActionID] = struct{}{}
	}
	allowed, err := perm.AllowedActions(known)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]any, len(p.calls))
	for _, c := range p.calls {
		targets[c.targetID] = &permissionDecision{Allow: allowed[c.ActionID], call: c}
	}
	return targets, nil
}

// memCheckPointStore is the in-process ADK checkpoint store. Entries are
// transient interrupt state with the same restart-loss semantics as sessions;
// durable Runner persistence waits for eino v0.10 and this store is the swap
// seam.
type memCheckPointStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemCheckPointStore() *memCheckPointStore {
	return &memCheckPointStore{data: map[string][]byte{}}
}

// Reserve before starting the asynchronous Runner. Deletion also revokes
// permission to save, even if an interrupt is still being encoded.
func (s *memCheckPointStore) reserve() (string, error) {
	id, err := newOpaqueID("checkpoint-")
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[id] = nil
	return id, nil
}

func (s *memCheckPointStore) Get(_ context.Context, checkPointID string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := s.data[checkPointID]
	return data, data != nil, nil
}

func (s *memCheckPointStore) Set(_ context.Context, checkPointID string, checkPoint []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, live := s.data[checkPointID]; !live {
		return fmt.Errorf("builtin checkpoint retired")
	}
	s.data[checkPointID] = checkPoint
	return nil
}

func (s *memCheckPointStore) Delete(_ context.Context, checkPointID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, checkPointID)
	return nil
}

// pendingCall is one gated tool call awaiting a decision.
type pendingCall struct {
	// targetID is the InterruptCtx address id — the ResumeParams.Targets key.
	targetID string
	PendingPermissionCall
}

// A private checkpoint can span multiple distinct public approval rounds.
// Each entry carries the entire exchange to commit on final success.
type pendingPermission struct {
	requestID    string
	checkpointID string
	brokerToken  string
	owner        string
	agentID      string
	sessionID    string
	runID        string
	eventCursor  ContinuationCursor
	// link* is the interaction span that produced this checkpoint. A resume
	// starts a new trace and links back to this asynchronous predecessor.
	linkTraceID   string
	linkSpanID    string
	routeID       string
	routeProtocol string
	virtualKeyID  string
	agentDepth    int
	// version guards materialization identity: a checkpoint must resume on
	// the graph that produced it, so a definition update invalidates the
	// pending permission.
	connectorVersion string
	routeVersion     string
	version          DefinitionVersion
	expiresAt        time.Time
	createdAt        time.Time
	calls            []pendingCall
	transcript       []*schema.Message
}

// permissionRegistry is the backend-owned opaque continuation store. Entries
// are one-shot on resume, but it never owns expiry: the common Agent permission
// broker claims expiry and calls Host.ExpirePermission for cleanup.
type permissionRegistry struct {
	mu        sync.Mutex
	byRequest map[string]*pendingPermission
}

func newPermissionRegistry() *permissionRegistry {
	return &permissionRegistry{byRequest: map[string]*pendingPermission{}}
}

func newPermissionRequestID() (string, error) {
	return newOpaqueID("perm-")
}

func newRunID() (string, error) {
	return newOpaqueID("run-")
}

func newOpaqueID(prefix string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate %s id: %w", strings.TrimSuffix(prefix, "-"), err)
	}
	return prefix + hex.EncodeToString(raw), nil
}

// register stores a pending permission after checking the per-agent cap.
// A true result reports a fail-closed rejection; only the common broker
// performs expiry cleanup.
func (r *permissionRegistry) register(p *pendingPermission, maxPending int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	live := 0
	for _, existing := range r.byRequest {
		if existing.agentID == p.agentID {
			live++
		}
	}
	if live >= maxPending || r.byRequest[p.requestID] != nil {
		return true
	}
	r.byRequest[p.requestID] = p
	return false
}

// lookup checks ownership before exposing even the session or cursor. The
// returned copy is immutable while the registry may still update its cursor.
func (r *permissionRegistry) lookup(agentID, requestID, owner string) (*pendingPermission, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.byRequest[requestID]
	if p == nil || p.agentID != agentID || p.owner != owner {
		return nil, false
	}
	copy := *p
	return &copy, true
}

// A resume must present the exact claim token bound during registration.
// Check at removal because the caller may have waited for the session while
// the broker registration was still in progress. Only cleanup passes nil.
func (r *permissionRegistry) take(agentID, requestID string, token *string) (*pendingPermission, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.byRequest[requestID]
	if p == nil || p.agentID != agentID || token != nil && p.brokerToken != *token {
		return nil, false
	}
	delete(r.byRequest, requestID)
	return p, true
}

func (r *permissionRegistry) storeCursor(agentID, requestID string, cursor ContinuationCursor) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.byRequest[requestID]
	if p == nil || p.agentID != agentID || p.runID != cursor.RunID {
		return false
	}
	p.eventCursor = cursor
	return true
}

// PendingPermissionView is the admin runtime view of one suspended turn.
type PendingPermissionView struct {
	RequestID string                  `json:"request_id"`
	AgentID   string                  `json:"agent_id"`
	SessionID string                  `json:"session_id"`
	RunID     string                  `json:"run_id"`
	CreatedAt time.Time               `json:"created_at"`
	ExpiresAt time.Time               `json:"expires_at"`
	Calls     []PendingPermissionCall `json:"calls"`
}

// PendingPermissionCall is the admin/SSE view of one gated tool call.
type PendingPermissionCall struct {
	ActionID    string `json:"action_id"`
	CallID      string `json:"call_id"`
	ConnectorID string `json:"connector_id"`
	ToolName    string `json:"name"`
	Arguments   string `json:"arguments,omitempty"`
}

func (r *permissionRegistry) list() []PendingPermissionView {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]PendingPermissionView, 0, len(r.byRequest))
	for _, p := range r.byRequest {
		out = append(out, pendingView(p))
	}
	return out
}

func pendingView(p *pendingPermission) PendingPermissionView {
	view := PendingPermissionView{
		RequestID: p.requestID,
		AgentID:   p.agentID,
		SessionID: p.sessionID,
		RunID:     p.runID,
		CreatedAt: p.createdAt,
		ExpiresAt: p.expiresAt,
		Calls:     make([]PendingPermissionCall, 0, len(p.calls)),
	}
	for _, c := range p.calls {
		view.Calls = append(view.Calls, c.PendingPermissionCall)
	}
	return view
}

// permissionTimeout resolves the definition's pending-decision TTL.
func permissionTimeout(p *agent.BuiltinPermissions) time.Duration {
	if p != nil && p.TimeoutSeconds > 0 {
		return time.Duration(p.TimeoutSeconds) * time.Second
	}
	return defaultPermissionTimeout
}

// permissionMaxPending resolves the definition's pending cap.
func permissionMaxPending(p *agent.BuiltinPermissions) int {
	if p != nil && p.MaxPending > 0 {
		return p.MaxPending
	}
	return defaultMaxPending
}
