package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/cloudwego/eino/adk"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
)

// suspendTurn parks an interrupted interactive turn: it registers the pending
// permission, pins the session and tells the client what needs deciding.
func (h *Host) suspendTurn(ctx context.Context, a agent.Agent, entry *hostEntry, handle *sessionHandle, runID, checkpointID string, result turnResult, emit EventSink) error {
	calls := pendingCallsFromInterrupt(result.interrupt)
	if checkpointID == "" || len(calls) == 0 {
		return fmt.Errorf("builtin agent produced an unsupported interrupt")
	}
	requestID, err := newPermissionRequestID()
	if err != nil {
		return err
	}
	perms := a.Runtime.Builtin.Permissions
	now := time.Now()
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
		checkpointID:     checkpointID,
		owner:            handle.sess.owner,
		connectorVersion: entry.connectorVersion,
		routeVersion:     result.routeVersion,
		createdAt:        now,
		expiresAt:        now.Add(permissionTimeout(perms)),
		calls:            calls,
		transcript:       result.transcript,
	}
	h.mu.Lock()
	if h.closed || h.tracked && h.versions[a.ID] != entry.version {
		h.mu.Unlock()
		return fmt.Errorf("%w: builtin definition retired", ErrInvalidRequest)
	}
	capReached := h.permissions.register(pending, permissionMaxPending(perms))
	if !capReached {
		handle.pin(requestID)
	}
	h.mu.Unlock()
	if capReached {
		usage.SpanFromContext(ctx).SetExtension(usage.BuiltinExtension{ResultStatus: "error"})
		return ErrPermissionCapacity
	}
	delivered := false
	defer func() {
		if !delivered {
			h.ExpirePermission(a.ID, requestID)
		}
	}()
	span := usage.SpanFromContext(ctx)
	span.AddAnnotation("permission_request_id", requestID)
	result.eventCounts[EventPermission]++
	span.SetExtension(usage.BuiltinExtension{
		RunID:               runID,
		PermissionRequestID: requestID,
		ResultStatus:        "interrupted",
		EventCounts:         result.eventCounts,
	})
	view := pendingView(pending)
	err = emit(TurnEvent{Event: EventPermission, RequestID: requestID, Permission: &view, Data: permissionEventData(view)})
	if err == nil {
		err = emit(TurnEvent{Event: EventDone, RequestID: requestID, StopReason: StopReasonPermissionRequired})
	}
	delivered = err == nil
	return err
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
	seen := map[string]bool{}
	for _, ic := range info.InterruptContexts {
		if ic == nil || !ic.IsRootCause {
			continue
		}
		pi, ok := ic.Info.(*permissionInterruptInfo)
		if !ok || pi == nil || ic.ID == "" || seen[ic.ID] {
			return nil
		}
		seen[ic.ID] = true
		actionID, err := newOpaqueID("action-")
		if err != nil {
			return nil
		}
		calls = append(calls, pendingCall{
			targetID: ic.ID,
			PendingPermissionCall: PendingPermissionCall{ActionID: actionID,
				CallID:      pi.CallID,
				ConnectorID: pi.ConnectorID,
				ToolName:    pi.ToolName,
				Arguments:   pi.Arguments},
		})
	}
	return calls
}

// permissionEventData is the permission SSE event payload.
func permissionEventData(view PendingPermissionView) json.RawMessage {
	raw, err := json.Marshal(map[string]any{
		"expires_at": view.ExpiresAt,
		"calls":      view.Calls,
	})
	if err != nil {
		return nil
	}
	return raw
}
