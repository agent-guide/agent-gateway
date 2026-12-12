package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
)

// ServeTurn resolves a definition for direct Host callers.
func (h *Host) ServeTurn(ctx context.Context, agentID string, req TurnRequest, emit EventSink) error {
	if h == nil || h.agents == nil {
		return fmt.Errorf("builtin host is not configured")
	}
	a, err := h.agents.Get(ctx, agentID)
	if errors.Is(err, agent.ErrAgentNotConfigured) {
		return fmt.Errorf("%w: %q", ErrAgentNotFound, agentID)
	}
	if err != nil {
		return err
	}
	return h.ServeDefinition(ctx, a, req, emit)
}

// CheckDepth applies to both fresh and resumed turns, before broker claim.
func CheckDepth(ctx context.Context, a agent.Agent) error {
	dims, _ := usage.DimensionsFromContext(ctx)
	if limit := a.Policy.MaxAgentDepth; limit > 0 && dims.AgentDepth >= limit {
		return fmt.Errorf("%w: agent depth limit exceeded", ErrInvalidRequest)
	}
	return nil
}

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

// ServeDefinition uses exactly the snapshot admitted by the runtime backend.
// Both kinds of segment share session serialization, admission and teardown.
func (h *Host) ServeDefinition(ctx context.Context, a agent.Agent, req TurnRequest, emit EventSink) (err error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return fmt.Errorf("builtin host closed")
	}
	h.work.Add(1)
	h.mu.Unlock()
	defer h.work.Done()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("builtin agent panicked: %v", r)
		}
	}()
	def := a.Runtime.Builtin
	if a.Disabled || a.Runtime.Type != agent.RuntimeTypeBuiltin || def == nil {
		return fmt.Errorf("%w: agent %q is disabled or unavailable", ErrInvalidRequest, a.ID)
	}
	if (req.Input == "") == (req.Permission == nil) {
		return fmt.Errorf("%w: exactly one of input and permission is required", ErrInvalidRequest)
	}
	if err = CheckDepth(ctx, a); err != nil {
		return err
	}
	timeout, limit := defaultTurnTimeout, defaultMaxConcurrentTurns
	if limits := def.Limits; limits != nil {
		if limits.TurnTimeoutSeconds > 0 {
			timeout = time.Duration(limits.TurnTimeoutSeconds) * time.Second
		}
		if limits.MaxConcurrentTurns > 0 {
			limit = limits.MaxConcurrentTurns
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	stop := context.AfterFunc(h.ctx, cancel)
	defer func() { stop(); cancel() }()

	version := Version(a)
	if version == (DefinitionVersion{}) {
		return fmt.Errorf("%w: invalid definition", ErrInvalidRequest)
	}
	owner := agent.ClientScope(ctx, a)
	runID, sessionID := req.RunID, req.SessionID
	operation, requestID := "turn", ""
	var pending *pendingPermission
	var targets map[string]any
	if perm := req.Permission; perm != nil {
		operation, requestID = "resume", strings.TrimSpace(perm.RequestID)
		p, ok := h.permissions.lookup(a.ID, requestID, owner)
		if !ok || sessionID != "" && sessionID != p.sessionID || runID != "" && runID != p.runID {
			return fmt.Errorf("%w: permission request not found or expired", ErrInvalidRequest)
		}
		pending = p
		targets, err = p.resumeTargets(perm)
		if err != nil {
			return err
		}
		sessionID, runID = p.sessionID, p.runID
		if perm.Outcome == "cancel" {
			limit = 0 // Cancellation only releases the pending checkpoint.
		}
	} else if runID == "" {
		if runID, err = newRunID(); err != nil {
			return err
		}
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	runEmit := correlatedSink(emit, runID, sessionID, requestID)
	span := usage.SpanFromContext(ctx)
	ext := usage.BuiltinExtension{Operation: operation, SessionID: sessionID, RunID: runID, PermissionRequestID: requestID}
	cancelBeforeRun := func() error {
		ext.ResultStatus = "cancelled"
		span.SetExtension(ext)
		if err := runEmit(TurnEvent{Event: EventSession}); err != nil {
			return err
		}
		return runEmit(TurnEvent{Event: EventDone, StopReason: StopReasonCancelled})
	}
	activity := &inflightTurn{
		agentID: a.ID, sessionID: sessionID, runID: runID, requestID: requestID,
		operation: operation, topologyKind: def.Topology.Kind, startedAt: time.Now().UTC(), stopPreparation: cancel,
	}
	if activity.topologyKind == "" {
		activity.topologyKind = agent.TopologyKindSingle
	}
	if limit > 0 {
		h.activity.register(activity)
		defer func() {
			if h.activity.deregister(activity) {
				// Only an explicit operator cancellation produces these frames.
				// A timeout or disconnect keeps its original error.
				err = cancelBeforeRun()
			}
		}()
	}
	// Keep the pending pin until we own the serial slot. Waiting for it
	// never consumes an agent concurrency slot.
	handle, history, err := h.beginSession(ctx, a.ID, sessionID, owner, version, limit)
	if err != nil {
		return err
	}
	defer handle.release()
	if limit > 0 {
		defer h.finish(a.ID)
	}
	ctx = withBuiltinRunDimensions(ctx, a.ID, runID)
	ctx = context.WithValue(ctx, depthLimitKey{}, a.Policy.MaxAgentDepth)
	span.SetExtension(usage.CommonExtension{AgentID: a.ID, RuntimeType: agent.RuntimeTypeBuiltin, RunID: runID})
	checkpointID := ""
	defer func() {
		if checkpointID != "" {
			_ = h.checkpoints.Delete(context.Background(), checkpointID)
		}
	}()
	if pending != nil {
		if _, ok := h.permissions.take(a.ID, requestID, &req.ContinuationToken); !ok {
			return fmt.Errorf("%w: permission request not found or expired", ErrInvalidRequest)
		}
		h.sessions.unpin(pending)
		checkpointID = pending.checkpointID
		// The broker checks expiry at claim. A direct Host call has no
		// broker or background expiry loop, so check the deadline here.
		if req.ContinuationToken == "" && !time.Now().Before(pending.expiresAt) {
			h.recordPermissionExpiry(pending)
			return fmt.Errorf("%w: permission request not found or expired", ErrInvalidRequest)
		}
		ext.LinkTraceID, ext.LinkSpanID = pending.linkTraceID, pending.linkSpanID
		span.AddAnnotation("permission_request_id", requestID)
		if req.Permission.Outcome == "cancel" {
			return cancelBeforeRun()
		}
		if version != pending.version || h.connectorVersion(a) != pending.connectorVersion {
			return fmt.Errorf("%w: agent definition changed", ErrInvalidRequest)
		}
	} else if id := handle.pendingID(); id != "" {
		return fmt.Errorf("%w: session has pending permission request %q; resume or cancel it first", ErrInvalidRequest, id)
	}
	entry, err := h.entry(ctx, a, version)
	if err != nil {
		return err
	}
	if pending != nil && pending.connectorVersion != entry.connectorVersion {
		return fmt.Errorf("%w: connector definition changed", ErrInvalidRequest)
	}
	result := turnResult{eventCounts: map[string]int{}, bufferDeltas: entry.bufferDeltas}
	if def.Permissions.Interactive() {
		if source, ok := h.models.(interface {
			RouteVersion(context.Context, []string) (string, error)
		}); ok {
			result.routeVersion, err = source.RouteVersion(ctx, a.Routes.LLMRouteIDs)
			if err != nil {
				return err
			}
			if pending != nil && pending.routeVersion != result.routeVersion {
				return fmt.Errorf("%w: model route changed", ErrInvalidRequest)
			}
		}
	}
	ext.TopologyKind = entry.topologyKind
	span.SetExtension(ext)
	if mw := def.Middlewares; mw != nil && mw.PlanTask != nil && mw.PlanTask.Enabled {
		ctx = withTaskBoard(ctx, handle.board())
	}

	var working workingHistory
	if mw := def.Middlewares; mw != nil && mw.Summarization != nil && mw.Summarization.Enabled {
		ctx = context.WithValue(ctx, workingHistoryKey{}, &working)
	}
	var input []*schema.Message
	cancelOpt, cancelFn := adk.WithCancel()
	opts := []adk.AgentRunOption{cancelOpt}
	if pending != nil {
		result.transcript = pending.transcript
	} else {
		user := schema.UserMessage(req.Input)
		result.transcript = turnTranscript{{message: user}}
		input = append(history, user)
		if def.Permissions.Interactive() {
			checkpointID, err = h.checkpoints.reserve()
			if err != nil {
				return err
			}
			opts = append(opts, adk.WithCheckPointID(checkpointID))
		}
	}
	// The first frame publishes the run ID. Its cancellation handle must
	// already be available even if the transport blocks while flushing it.
	if !h.activity.startRunner(activity, cancelFn) {
		return ctx.Err()
	}
	if err := runEmit(TurnEvent{Event: EventSession}); err != nil {
		return err
	}
	var iter *adk.AsyncIterator[*adk.AgentEvent]
	if pending == nil {
		iter = entry.runner.Run(ctx, input, opts...)
	} else {
		iter, err = entry.runner.ResumeWithParams(ctx, checkpointID, &adk.ResumeParams{Targets: targets}, opts...)
		if err != nil {
			return fmt.Errorf("resume builtin turn: %w", err)
		}
	}
	err = driveIter(iter, runEmit, &result)
	// A provider can return an opaque transport error when the segment
	// deadline interrupts a call. Keep the gateway timeout observable.
	if ctx.Err() == context.DeadlineExceeded {
		err = context.DeadlineExceeded
	}
	span.SetExtension(usage.BuiltinExtension{ModelSteps: usage.Int(result.modelSteps), ToolSteps: usage.Int(result.toolSteps), EventCounts: result.eventCounts})
	if err != nil {
		// A force cancel can reach MessageStream.Recv before the Runner
		// emits its terminal CancelError on the outer event iterator.
		var cancelErr *adk.CancelError
		if errors.Is(err, adk.ErrStreamCanceled) || errors.As(err, &cancelErr) {
			span.SetExtension(usage.BuiltinExtension{ResultStatus: "cancelled"})
			return runEmit(TurnEvent{Event: EventDone, StopReason: StopReasonCancelled})
		}
		span.SetExtension(usage.BuiltinExtension{ResultStatus: "error"})
		// The public sequencer owns terminal error mapping and delivery.
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if result.interrupt != nil {
		if err := h.suspendTurn(ctx, a, entry, handle, runID, checkpointID, result, runEmit); err != nil {
			return err
		}
		checkpointID = "" // the pending record now owns it
		return nil
	}
	if err := runEmit(TurnEvent{Event: EventDone, StopReason: "end_turn"}); err != nil {
		span.SetExtension(usage.BuiltinExtension{ResultStatus: "error"})
		return err
	}
	next := working.messages()
	if len(next) == 0 {
		next = result.transcript.appendTo(history)
	}
	handle.commit(next)
	span.SetExtension(usage.BuiltinExtension{ResultStatus: "success"})
	return nil
}

type depthLimitKey struct{}

// Depth follows delegation edges. Sibling calls and loop iterations
// retain their parent-relative depth instead of accumulating it.
func nodeContext(ctx context.Context, depth int) (context.Context, error) {
	if depth == 0 {
		return ctx, nil
	}
	dims, _ := usage.DimensionsFromContext(ctx)
	dims.AgentDepth += depth
	if limit, _ := ctx.Value(depthLimitKey{}).(int); limit > 0 && dims.AgentDepth >= limit {
		return nil, fmt.Errorf("%w: agent depth limit exceeded", ErrInvalidRequest)
	}
	return usage.ContextWithDimensions(ctx, dims), nil
}
