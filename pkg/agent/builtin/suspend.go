package builtin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
)

// suspendTurn parks an interrupted interactive turn: it registers the pending
// permission (fail-closed on capacity), releases the session, and tells the
// client what needs deciding. priorTranscript carries messages accumulated by
// earlier segments of the same suspended turn.
func (h *Host) suspendTurn(ctx context.Context, a agent.Agent, entry *hostEntry, handle *sessionHandle, runID, requestID string, userMsg *schema.Message, priorTranscript []*schema.Message, result turnResult, emit EventSink) error {
	calls := pendingCallsFromInterrupt(result.interrupt)
	if requestID == "" || len(calls) == 0 {
		// Only the approval gate interrupts in a builtin graph; anything else
		// (or an interrupt without a checkpoint id) is unresumable.
		if requestID != "" {
			_ = h.checkpoints.Delete(context.Background(), requestID)
		}
		handle.release()
		usage.SpanFromContext(ctx).SetExtension(usage.BuiltinExtension{ResultStatus: "error"})
		err := fmt.Errorf("builtin agent produced an unsupported interrupt")
		_ = emit(TurnEvent{Event: EventError, Message: err.Error()})
		return err
	}
	perms := a.Runtime.Builtin.Permissions
	now := nowFunc()
	dims, _ := usage.DimensionsFromContext(ctx)
	pending := &pendingPermission{
		requestID:        requestID,
		agentID:          a.ID,
		sessionID:        handle.sessionID(),
		runID:            runID,
		linkTraceID:      dims.TraceID,
		linkSpanID:       dims.SpanID,
		routeID:          dims.RouteID,
		routeProtocol:    dims.RouteProtocol,
		virtualKeyID:     dims.VirtualKeyID,
		agentDepth:       dims.AgentDepth,
		version:          entry.version,
		connectorVersion: entry.connectorVersion,
		createdAt:        now,
		expiresAt:        now.Add(permissionTimeout(perms)),
		calls:            calls,
		userMsg:          userMsg,
		transcript:       append(priorTranscript, result.transcript...),
	}
	h.mu.Lock()
	if h.closed || h.tracked && h.versions[a.ID] != entry.version {
		h.mu.Unlock()
		_ = h.checkpoints.Delete(context.Background(), requestID)
		handle.release()
		return fmt.Errorf("%w: builtin definition retired", ErrInvalidRequest)
	}
	capReached := h.permissions.register(pending, permissionMaxPending(perms))
	if !capReached {
		h.sessions.setPendingPermission(a.ID, handle.sessionID(), true)
	}
	h.mu.Unlock()
	if capReached {
		_ = h.checkpoints.Delete(context.Background(), requestID)
		handle.release()
		usage.SpanFromContext(ctx).SetExtension(usage.BuiltinExtension{ResultStatus: "error"})
		_ = emit(TurnEvent{Event: EventError, Message: ErrPermissionCapacity.Error()})
		return ErrPermissionCapacity
	}
	handle.release()
	span := usage.SpanFromContext(ctx)
	span.AddAnnotation("permission_request_id", requestID)
	result.eventCounts[EventPermission]++
	span.SetExtension(usage.BuiltinExtension{
		RunID:               runID,
		PermissionRequestID: requestID,
		ResultStatus:        "interrupted",
		EventCounts:         result.eventCounts,
	})
	if err := emit(TurnEvent{Event: EventPermission, RequestID: requestID, Data: permissionEventData(pending)}); err != nil {
		h.ExpirePermission(a.ID, requestID)
		return err
	}
	return emit(TurnEvent{Event: EventDone, RequestID: requestID, StopReason: StopReasonPermissionRequired})
}

func (h *Host) recordPermissionExpiry(p *pendingPermission) {
	if h.observer == nil || p == nil {
		return
	}
	span, _ := h.observer.Begin(context.Background(), usage.InteractionDimensions{
		RouteID: p.routeID, RouteKind: "builtin", RouteProtocol: p.routeProtocol,
		VirtualKeyID: p.virtualKeyID, AgentDepth: p.agentDepth, AgentID: p.agentID,
		RuntimeType: agent.RuntimeTypeBuiltin, RunID: p.runID,
	})
	span.SetExtension(usage.BuiltinExtension{
		Operation: "permission_expire", SessionID: p.sessionID, RunID: p.runID,
		PermissionRequestID: p.requestID, LinkTraceID: p.linkTraceID,
		LinkSpanID: p.linkSpanID, ResultStatus: "expired",
	})
	span.Finish(usage.InteractionOutcome{Success: true, StatusCode: 200})
}

func withBuiltinRunDimensions(ctx context.Context, agentID, runID string) context.Context {
	dims, _ := usage.DimensionsFromContext(ctx)
	dims.AgentID = agentID
	dims.RuntimeType = agent.RuntimeTypeBuiltin
	dims.RunID = runID
	return usage.ContextWithDimensions(ctx, dims)
}

// pendingCallsFromInterrupt extracts the approval gate's root-cause interrupt
// points; other interrupt sources yield nothing and fail the turn upstream.
func pendingCallsFromInterrupt(info *adk.InterruptInfo) []pendingCall {
	var calls []pendingCall
	for _, ic := range info.InterruptContexts {
		if ic == nil || !ic.IsRootCause {
			continue
		}
		pi, ok := ic.Info.(*permissionInterruptInfo)
		if !ok {
			continue
		}
		calls = append(calls, pendingCall{
			targetID:    ic.ID,
			CallID:      pi.CallID,
			ConnectorID: pi.ConnectorID,
			ToolName:    pi.ToolName,
			Arguments:   pi.Arguments,
		})
	}
	return calls
}

// permissionEventData is the permission SSE event payload.
func permissionEventData(p *pendingPermission) json.RawMessage {
	view := pendingView(p)
	raw, err := json.Marshal(map[string]any{
		"expires_at": view.ExpiresAt,
		"calls":      view.Calls,
	})
	if err != nil {
		return nil
	}
	return raw
}
