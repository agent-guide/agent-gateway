package builtin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
)

func (h *Host) admit(id string, limit int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active[id] >= limit {
		return false
	}
	h.active[id]++
	return true
}

func (h *Host) finish(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.active[id]--
	if h.active[id] == 0 {
		delete(h.active, id)
	}
}

// ServeTurn runs one turn of a builtin agent and streams events to emit.
// Client-correctable failures wrap ErrInvalidRequest; concurrency rejection
// wraps ErrTurnLimitExceeded; unknown agents wrap ErrAgentNotFound.
func (h *Host) ServeTurn(ctx context.Context, agentID string, req TurnRequest, emit EventSink) error {
	if h == nil {
		return fmt.Errorf("builtin host is not configured")
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return fmt.Errorf("builtin host closed")
	}
	h.work.Add(1)
	h.mu.Unlock()
	defer h.work.Done()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(h.ctx, cancel)
	defer func() { stop(); cancel() }()
	a, err := h.agents.Get(ctx, agentID)
	if err != nil {
		if errors.Is(err, agent.ErrAgentNotConfigured) {
			return fmt.Errorf("%w: %q", ErrAgentNotFound, agentID)
		}
		return err
	}
	if a.Runtime.Type != agent.RuntimeTypeBuiltin || a.Runtime.Builtin == nil {
		return fmt.Errorf("%w: agent %q is not a builtin-runtime agent", ErrInvalidRequest, agentID)
	}
	if a.Disabled {
		return fmt.Errorf("%w: agent %q is disabled", ErrInvalidRequest, agentID)
	}
	if req.Input != "" && req.Permission != nil {
		return fmt.Errorf("%w: input and permission are mutually exclusive", ErrInvalidRequest)
	}
	timeout := defaultTurnTimeout
	if limits := a.Runtime.Builtin.Limits; limits != nil && limits.TurnTimeoutSeconds > 0 {
		timeout = time.Duration(limits.TurnTimeoutSeconds) * time.Second
	}
	ctx, expire := context.WithTimeout(ctx, timeout)
	defer expire()
	if req.Permission != nil {
		return h.servePermissionTurn(ctx, a, req, emit)
	}
	if req.Input == "" {
		return fmt.Errorf("%w: input is required", ErrInvalidRequest)
	}
	if dims, ok := usage.DimensionsFromContext(ctx); ok {
		if maxDepth := a.Policy.MaxAgentDepth; maxDepth > 0 && dims.AgentDepth >= maxDepth {
			return fmt.Errorf("%w: agent depth limit exceeded", ErrInvalidRequest)
		}
	}

	entry, err := h.entry(ctx, a, Version(a))
	if err != nil {
		return err
	}

	turnCtx := ctx
	// begin serializes turns on the same session: a concurrent turn for this
	// session id waits here until the in-flight one commits or releases, so
	// histories never interleave or lose an exchange. The wait is
	// context-aware and happens BEFORE the concurrency semaphore, so waiting
	// same-session turns never occupy max_concurrent_turns slots.
	handle, history, err := h.sessions.begin(turnCtx, agentID, req.SessionID)
	if err != nil {
		return err
	}
	sessionID := handle.sessionID()
	runID := req.RunID
	if runID == "" {
		// Direct Host callers may omit the run id. Route execution supplies it
		// at the common execution boundary and the Host preserves it verbatim.
		runID, err = newRunID()
		if err != nil {
			handle.release()
			return err
		}
	}
	turnCtx = withBuiltinRunDimensions(turnCtx, agentID, runID)
	// A session suspended on a pending permission only moves forward through
	// an explicit resume or cancel; new input is rejected rather than
	// silently discarding the suspended work (§5.7.7).
	if pendingID, live := h.permissions.liveForSession(agentID, sessionID); true {
		if live {
			handle.release()
			return fmt.Errorf("%w: session has pending permission request %q; resume or cancel it first", ErrInvalidRequest, pendingID)
		}
	}
	if mw := a.Runtime.Builtin.Middlewares; mw != nil && mw.PlanTask != nil && mw.PlanTask.Enabled {
		// The plantask backend is stateless; the session's task board travels
		// on the turn context so task tools operate session-scoped storage.
		turnCtx = withTaskBoard(turnCtx, handle.board())
	}

	limit := defaultMaxConcurrentTurns
	if limits := a.Runtime.Builtin.Limits; limits != nil && limits.MaxConcurrentTurns > 0 {
		limit = limits.MaxConcurrentTurns
	}
	if !h.admit(a.ID, limit) {
		handle.release()
		return ErrTurnLimitExceeded
	}
	defer h.finish(a.ID)
	span := usage.SpanFromContext(ctx)
	span.SetExtension(usage.CommonExtension{AgentID: agentID, RuntimeType: agent.RuntimeTypeBuiltin, RunID: runID})
	span.SetExtension(usage.BuiltinExtension{
		Operation:    "turn",
		SessionID:    sessionID,
		RunID:        runID,
		TopologyKind: entry.topologyKind,
	})

	userMsg := schema.UserMessage(req.Input)
	input := make([]*schema.Message, 0, len(history)+1)
	input = append(input, history...)
	input = append(input, userMsg)

	// Interactive mode runs under a preallocated checkpoint id so a
	// tool-permission interrupt can suspend the turn; the id doubles as the
	// permission request id. No checkpoint is written unless an interrupt
	// happens.
	var runOpts []adk.AgentRunOption
	requestID := ""
	if a.Runtime.Builtin.Permissions.Interactive() {
		requestID, err = newPermissionRequestID()
		if err != nil {
			handle.release()
			return err
		}
		runOpts = append(runOpts, adk.WithCheckPointID(requestID))
	}
	runEmit := correlatedSink(emit, runID, sessionID, "")
	if err := runEmit(TurnEvent{Event: EventSession}); err != nil {
		handle.release()
		return err
	}

	// WithCancel exposes an operator cancel handle for this run; register it so
	// force/graceful cancel can reach a running (or stuck) turn, and deregister
	// once the run returns.
	cancelOpt, cancelFn := adk.WithCancel()
	runOpts = append(runOpts, cancelOpt)
	activity := &inflightTurn{
		agentID:      agentID,
		sessionID:    sessionID,
		runID:        runID,
		requestID:    requestID,
		operation:    "turn",
		topologyKind: entry.topologyKind,
		startedAt:    time.Now().UTC(),
		cancel:       cancelFn,
	}
	h.activity.register(activity)
	defer h.activity.deregister(activity)

	result, runErr := h.runTurn(turnCtx, entry, input, runEmit, runOpts...)
	usage.SpanFromContext(ctx).SetExtension(usage.BuiltinExtension{
		ModelSteps:  usage.Int(result.modelSteps),
		ToolSteps:   usage.Int(result.toolSteps),
		EventCounts: result.eventCounts,
	})
	if runErr != nil {
		if requestID != "" {
			// An error (or cancel) after a saved interrupt would orphan the
			// checkpoint.
			_ = h.checkpoints.Delete(context.Background(), requestID)
		}
		handle.release()
		var cancelErr *adk.CancelError
		if errors.As(runErr, &cancelErr) {
			// Operator cancel: the turn was aborted, so the partial exchange is
			// discarded (released above, not committed) and the client gets a
			// clean cancelled terminal instead of an error.
			usage.SpanFromContext(ctx).SetExtension(usage.BuiltinExtension{ResultStatus: "cancelled"})
			return runEmit(TurnEvent{Event: EventDone, StopReason: StopReasonCancelled})
		}
		usage.SpanFromContext(ctx).SetExtension(usage.BuiltinExtension{ResultStatus: "error"})
		_ = runEmit(TurnEvent{Event: EventError, Message: runErr.Error()})
		return runErr
	}
	if result.interrupt != nil {
		return h.suspendTurn(ctx, a, entry, handle, runID, requestID, userMsg, nil, result, runEmit)
	}
	handle.commit(append([]*schema.Message{userMsg}, result.transcript...))
	usage.SpanFromContext(ctx).SetExtension(usage.BuiltinExtension{ResultStatus: "success"})
	return runEmit(TurnEvent{Event: EventDone, StopReason: "end_turn"})
}

// servePermissionTurn resolves a suspended turn: cancel discards it, and
// per-call decisions resume the checkpointed run on a fresh SSE stream.
// Pending entries are one-shot — taken before any execution — so a request
// resolves at most once no matter what happens next.
func (h *Host) servePermissionTurn(ctx context.Context, a agent.Agent, req TurnRequest, emit EventSink) error {
	perm := req.Permission
	requestID := strings.TrimSpace(perm.RequestID)
	if requestID == "" {
		return fmt.Errorf("%w: permission.request_id is required", ErrInvalidRequest)
	}
	if perm.Outcome != "" && perm.Outcome != "cancel" {
		return fmt.Errorf("%w: permission.outcome must be empty or %q", ErrInvalidRequest, "cancel")
	}
	decisions := map[string]bool{}
	for _, d := range perm.Decisions {
		switch d.Outcome {
		case "allow", "deny":
		default:
			return fmt.Errorf("%w: decision outcome for call %q must be %q or %q", ErrInvalidRequest, d.CallID, "allow", "deny")
		}
		if _, dup := decisions[d.CallID]; dup {
			return fmt.Errorf("%w: duplicate decision for call %q", ErrInvalidRequest, d.CallID)
		}
		decisions[d.CallID] = d.Outcome == "allow"
	}

	pending, ok := h.permissions.take(requestID)
	if !ok {
		return fmt.Errorf("%w: permission request %q not found or expired", ErrInvalidRequest, requestID)
	}
	dropPending := func() {
		_ = h.checkpoints.Delete(context.Background(), requestID)
		h.sessions.setPendingPermission(pending.agentID, pending.sessionID, false)
	}
	span := usage.SpanFromContext(ctx)
	span.AddAnnotation("permission_request_id", requestID)
	span.SetExtension(usage.BuiltinExtension{
		Operation:           "resume",
		SessionID:           pending.sessionID,
		RunID:               pending.runID,
		PermissionRequestID: requestID,
		LinkTraceID:         pending.linkTraceID,
		LinkSpanID:          pending.linkSpanID,
	})
	resumeEmit := correlatedSink(emit, pending.runID, pending.sessionID, requestID)
	if pending.agentID != a.ID {
		dropPending()
		return fmt.Errorf("%w: permission request %q does not belong to agent %q", ErrInvalidRequest, requestID, a.ID)
	}
	if req.SessionID != "" && req.SessionID != pending.sessionID {
		dropPending()
		return fmt.Errorf("%w: permission request %q belongs to a different session", ErrInvalidRequest, requestID)
	}
	if Version(a) != pending.version || pending.connectorVersion != h.connectorVersion(a) {
		// A checkpoint must resume on the graph that produced it.
		dropPending()
		return fmt.Errorf("%w: agent definition changed; permission request %q is invalidated", ErrInvalidRequest, requestID)
	}
	for callID := range decisions {
		if !slices.ContainsFunc(pending.calls, func(c pendingCall) bool { return c.CallID == callID }) {
			dropPending()
			return fmt.Errorf("%w: decision references unknown call %q", ErrInvalidRequest, callID)
		}
	}
	ctx = withBuiltinRunDimensions(ctx, a.ID, pending.runID)
	span.SetExtension(usage.CommonExtension{AgentID: a.ID, RuntimeType: agent.RuntimeTypeBuiltin, RunID: pending.runID})

	if perm.Outcome == "cancel" {
		dropPending()
		span.SetExtension(usage.BuiltinExtension{ResultStatus: "cancelled"})
		if err := resumeEmit(TurnEvent{Event: EventSession}); err != nil {
			return err
		}
		return resumeEmit(TurnEvent{Event: EventDone, StopReason: StopReasonCancelled})
	}

	entry, err := h.entry(ctx, a, Version(a))
	if err != nil {
		dropPending()
		return err
	}
	// Materialization may observe a replacement after the initial version
	// check. Resume only on the graph whose tools produced this checkpoint.
	if entry.connectorVersion != pending.connectorVersion {
		dropPending()
		return fmt.Errorf("%w: connector definition changed; permission request %q is invalidated", ErrInvalidRequest, requestID)
	}
	turnCtx := ctx
	handle, _, err := h.sessions.begin(turnCtx, a.ID, pending.sessionID)
	if err != nil {
		dropPending()
		return err
	}
	if mw := a.Runtime.Builtin.Middlewares; mw != nil && mw.PlanTask != nil && mw.PlanTask.Enabled {
		turnCtx = withTaskBoard(turnCtx, handle.board())
	}
	limit := defaultMaxConcurrentTurns
	if limits := a.Runtime.Builtin.Limits; limits != nil && limits.MaxConcurrentTurns > 0 {
		limit = limits.MaxConcurrentTurns
	}
	if !h.admit(a.ID, limit) {
		dropPending()
		handle.release()
		return ErrTurnLimitExceeded
	}
	defer h.finish(a.ID)
	span.SetExtension(usage.BuiltinExtension{
		Operation:    "resume",
		SessionID:    pending.sessionID,
		RunID:        pending.runID,
		TopologyKind: entry.topologyKind,
	})
	if err := resumeEmit(TurnEvent{Event: EventSession}); err != nil {
		dropPending()
		handle.release()
		return err
	}

	// A resumed turn is cancellable just like a fresh one.
	cancelOpt, cancelFn := adk.WithCancel()
	activity := &inflightTurn{
		agentID:      a.ID,
		sessionID:    pending.sessionID,
		runID:        pending.runID,
		requestID:    requestID,
		operation:    "resume",
		topologyKind: entry.topologyKind,
		startedAt:    time.Now().UTC(),
		cancel:       cancelFn,
	}
	h.activity.register(activity)
	defer h.activity.deregister(activity)

	// Unanswered calls are denied (fail-closed); every pending interrupt
	// point gets targeted so no gate is left to re-interrupt on its own.
	targets := make(map[string]any, len(pending.calls))
	for _, c := range pending.calls {
		targets[c.targetID] = &permissionDecision{Allow: decisions[c.CallID]}
	}
	result, runErr := h.resumeTurn(turnCtx, entry, requestID, targets, resumeEmit, cancelOpt)
	span.SetExtension(usage.BuiltinExtension{
		ModelSteps:  usage.Int(result.modelSteps),
		ToolSteps:   usage.Int(result.toolSteps),
		EventCounts: result.eventCounts,
	})
	if runErr != nil {
		dropPending()
		handle.release()
		var cancelErr *adk.CancelError
		if errors.As(runErr, &cancelErr) {
			span.SetExtension(usage.BuiltinExtension{ResultStatus: "cancelled"})
			return resumeEmit(TurnEvent{Event: EventDone, StopReason: StopReasonCancelled})
		}
		span.SetExtension(usage.BuiltinExtension{ResultStatus: "error"})
		_ = resumeEmit(TurnEvent{Event: EventError, Message: runErr.Error()})
		return runErr
	}
	if result.interrupt != nil {
		// The continued run hit another gated call: re-suspend under the same
		// request id (the runner rewrote the checkpoint in place).
		return h.suspendTurn(ctx, a, entry, handle, pending.runID, requestID, pending.userMsg, pending.transcript, result, resumeEmit)
	}
	_ = h.checkpoints.Delete(context.Background(), requestID)
	transcript := make([]*schema.Message, 0, 1+len(pending.transcript)+len(result.transcript))
	transcript = append(transcript, pending.userMsg)
	transcript = append(transcript, pending.transcript...)
	transcript = append(transcript, result.transcript...)
	handle.commit(transcript)
	h.sessions.setPendingPermission(pending.agentID, pending.sessionID, false)
	span.SetExtension(usage.BuiltinExtension{ResultStatus: "success"})
	return resumeEmit(TurnEvent{Event: EventDone, StopReason: "end_turn"})
}
