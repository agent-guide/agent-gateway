package dispatcher

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/agent-guide/agent-gateway/internal/httpjson"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"go.uber.org/zap"
)

// dispatchAgent serves kind=agent ingress for Agent Turn Protocol and A2A
// (docs/design/agents-control-plane.md): resolve the AgentRouteConfig,
// resolve the target Agent from the manager's definition snapshot (never the
// config store), reject disabled Agents before any stream starts, match the
// endpoint operation, resolve the backend by runtime.type, check the backend
// capability for optional operations, and execute through the backend adapter.
// The guaranteed operation is POST /turn (SSE with the common event envelope);
// /permission, /sessions, and /sessions/{id}/transcript are capabilities and
// fail closed with capability_not_supported.
func (h *Handler) dispatchAgent(w http.ResponseWriter, r *http.Request, next NextHandler, cfg routecore.RouteConfig) error {
	if !h.agentEnabled {
		return serveNextOrNotFound(next, w, r)
	}
	routeResolver := h.gateway.AgentRouteResolver()
	if routeResolver == nil {
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", http.StatusServiceUnavailable, w, r, "resolve agent route", "agent route resolver is not configured", fmt.Errorf("agent route resolver is not configured"))
	}
	route, err := routeResolver.Resolve(r.Context(), cfg)
	if err != nil {
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", http.StatusBadGateway, w, r, "resolve agent route", "failed to resolve agent route", err)
	}
	if route == nil {
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", http.StatusServiceUnavailable, w, r, "resolve agent route", "agent route is not configured", fmt.Errorf("agent route %q is not configured", cfg.ID))
	}
	logRequestPhase(h.logger, "dispatcher: agent route resolved", r,
		zap.String("route_id", route.ID),
		zap.String("agent_id", route.AgentID),
		zap.String("path_prefix", route.MatchPolicy.PathPrefix),
	)

	rewritten := RewriteLLMRoutePath(r, route.MatchPolicy.PathPrefix)
	if route.Protocol == routecore.RouteProtocolA2A {
		return h.dispatchA2A(w, rewritten, route)
	}
	if route.Protocol != routecore.RouteProtocolAT {
		return WriteDispatchError(h.logger, string(route.Protocol), route.ID, "", http.StatusServiceUnavailable, w, rewritten, "dispatch agent request", "agent route protocol is not configured", fmt.Errorf("unsupported agent route protocol %q", route.Protocol))
	}
	endpoint, sessionID, matched := matchAgentRouteEndpoint(rewritten.URL.Path)
	if !matched {
		return serveNextOrNotFound(next, w, r)
	}

	// The Agent definition comes from the manager's immutable generation
	// snapshot; per-request dispatch must not read the config store.
	agentManager := h.gateway.AgentManager()
	if agentManager == nil {
		return WriteDispatchError(h.logger, string(route.Protocol), route.ID, "", http.StatusServiceUnavailable, w, rewritten, "dispatch agent request", "agent manager is not configured", fmt.Errorf("agent manager is not configured"))
	}
	if err := agentManager.CheckExecutionID(route.AgentID); err != nil {
		return writeRuntimePreStreamError(w, rewritten, agentexecution.NewError(agentexecution.ErrorBackendUnavailable, err.Error()))
	}
	a, ok := agentManager.GetSnapshot(route.AgentID)
	if !ok {
		return writeRuntimePreStreamError(w, rewritten, agentexecution.NewError(agentexecution.ErrorAgentNotFound, "agent not found"))
	}
	if err := agentManager.CheckExecution(a); err != nil {
		return writeRuntimePreStreamError(w, rewritten, agentexecution.NewError(agentexecution.ErrorBackendUnavailable, err.Error()))
	}
	// Record the typed operation identity as soon as the target Agent is known,
	// but do not declare success until the selected operation completes.
	setAgentOperationExtension(rewritten.Context(), a, endpoint, sessionID, "")
	if a.Disabled {
		return writeAgentRuntimePreStreamError(w, rewritten, a, endpoint, sessionID, agentexecution.NewError(agentexecution.ErrorAgentDisabled, "agent is disabled"))
	}
	backend, err := h.gateway.RuntimeRegistry().Resolve(a.Runtime.Type)
	if err != nil {
		return writeAgentRuntimePreStreamError(w, rewritten, a, endpoint, sessionID, err)
	}
	caps, err := backend.Capabilities(rewritten.Context(), a)
	if err != nil {
		return writeAgentRuntimePreStreamError(w, rewritten, a, endpoint, sessionID, err)
	}
	if !caps.Executable {
		return writeAgentRuntimePreStreamError(w, rewritten, a, endpoint, sessionID, agentexecution.NewError(agentexecution.ErrorRuntimeNotExecutable, "agent runtime is not executable"))
	}

	switch endpoint {
	case "turn":
		if rewritten.Method != http.MethodPost {
			setAgentOperationExtension(rewritten.Context(), a, endpoint, sessionID, "error")
			usage.SpanFromContext(rewritten.Context()).AddAnnotation("error_type", "method_not_allowed")
			return httpjson.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return h.serveAgentTurn(w, rewritten, backend, a)
	case "permission":
		if rewritten.Method != http.MethodPost {
			setAgentOperationExtension(rewritten.Context(), a, endpoint, sessionID, "error")
			usage.SpanFromContext(rewritten.Context()).AddAnnotation("error_type", "method_not_allowed")
			return httpjson.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return h.serveAgentPermission(w, rewritten, backend, a, caps)
	case "sessions":
		if rewritten.Method != http.MethodGet {
			setAgentOperationExtension(rewritten.Context(), a, endpoint, sessionID, "error")
			usage.SpanFromContext(rewritten.Context()).AddAnnotation("error_type", "method_not_allowed")
			return httpjson.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return h.serveAgentSessions(w, rewritten, backend, a, caps)
	case "transcript":
		if rewritten.Method != http.MethodGet {
			setAgentOperationExtension(rewritten.Context(), a, endpoint, sessionID, "error")
			usage.SpanFromContext(rewritten.Context()).AddAnnotation("error_type", "method_not_allowed")
			return httpjson.Error(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return h.serveAgentTranscript(w, rewritten, backend, a, sessionID, caps)
	default:
		return serveNextOrNotFound(next, w, r)
	}
}

func matchAgentRouteEndpoint(path string) (endpoint string, sessionID string, matched bool) {
	switch path {
	case "/turn":
		return "turn", "", true
	case "/permission":
		return "permission", "", true
	case "/sessions":
		return "sessions", "", true
	}
	if !strings.HasPrefix(path, "/sessions/") || !strings.HasSuffix(path, "/transcript") {
		return "", "", false
	}
	rawID := strings.TrimSuffix(strings.TrimPrefix(path, "/sessions/"), "/transcript")
	rawID = strings.Trim(rawID, "/")
	if rawID == "" || strings.Contains(rawID, "/") {
		return "", "", false
	}
	id, err := url.PathUnescape(rawID)
	if err != nil || strings.TrimSpace(id) == "" {
		return "", "", false
	}
	return "transcript", strings.TrimSpace(id), true
}

func (h *Handler) serveAgentTurn(w http.ResponseWriter, r *http.Request, backend agentexecution.Backend, a agentpkg.Agent) error {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, MaxACPRequestBodyBytes)
	}
	// The AgentRouteConfig wire accepts only the common fields plus the versioned
	// options envelope; unknown top-level, envelope, or selected-runtime
	// fields fail with unsupported_option instead of being ignored (§6.5).
	req, err := agentexecution.DecodeTurnRequest(r.Body)
	if err != nil {
		return writeAgentRuntimePreStreamError(w, r, a, "turn", "", err)
	}
	req.Input = strings.TrimSpace(req.Input)
	if req.Input == "" && req.Permission == nil {
		return writeAgentRuntimePreStreamError(w, r, a, "turn", req.SessionID, agentexecution.NewError(agentexecution.ErrorInvalidRequest, "input or permission is required"))
	}
	if a.Runtime.Type == agentpkg.RuntimeTypeACP {
		var opts struct {
			ThreadID        string            `json:"thread_id"`
			CWD             string            `json:"cwd"`
			Model           string            `json:"model"`
			FreshSession    bool              `json:"fresh_session"`
			ConfigOverrides map[string]string `json:"config_overrides"`
		}
		if err := agentexecution.DecodeRuntimeOptions(req.Options.Runtime, &opts); err == nil {
			usage.SpanFromContext(r.Context()).SetExtension(usage.ACPExtension{
				ThreadID: strings.TrimSpace(opts.ThreadID), SessionID: strings.TrimSpace(req.SessionID),
				FreshSession: usage.Bool(opts.FreshSession),
			})
		}
	}
	sequencer, err := agentexecution.NewTurnSequencer(r.Context(), backend, a, req)
	if err != nil {
		return writeAgentRuntimePreStreamError(w, r, a, "turn", req.SessionID, err)
	}
	req.RunID = sequencer.RunID()
	r = r.WithContext(bindRuntimeRequestContext(r.Context(), a.ID, a.Runtime.Type, req.RunID, req.SessionID, permissionRequestID(req.Permission)))
	usage.SpanFromContext(r.Context()).SetExtension(usage.CommonExtension{AgentID: a.ID, RuntimeType: a.Runtime.Type, RunID: req.RunID})
	logRequestPhase(h.logger, "dispatcher: agent run initialized", r)
	if a.Runtime.Type == agentpkg.RuntimeTypeACP {
		dims, _ := usage.DimensionsFromContext(r.Context())
		logger := h.logger.With(zap.String("agent_id", a.ID), zap.String("runtime_type", a.Runtime.Type),
			zap.String("run_id", req.RunID), zap.String("trace_id", dims.TraceID), zap.String("span_id", dims.SpanID))
		r = r.WithContext(acpsession.WithDiagnosticLogger(r.Context(), logger))
	}

	// SSE headers are written lazily on the first event so synchronous backend
	// validation failures return real HTTP status codes; mid-stream failures
	// become the sequencer-owned terminal SSE error event.
	sink := newAgentSSESink(w)
	emit := agentexecution.EventSink(sink.emit)
	if a.Runtime.Type == agentpkg.RuntimeTypeACP {
		counts := map[string]int{}
		emit = observeAgentACPEvents(r.Context(), emit, counts)
	}
	var outcome atomic.Value
	outcome.Store("success")
	next := emit
	emit = func(ev agentexecution.TurnEvent) error {
		if ev.Event == agentexecution.EventError {
			outcome.Store("error")
		}
		if ev.Event == agentexecution.EventDone {
			var terminal struct {
				StopReason string `json:"stop_reason"`
			}
			if json.Unmarshal(ev.Data, &terminal) == nil {
				switch terminal.StopReason {
				case agentexecution.StopReasonCancelled:
					outcome.Store("cancelled")
				case agentexecution.StopReasonPermissionRequired:
					outcome.Store("permission_required")
				}
			}
		}
		return next(ev)
	}
	segmentStart := time.Now()
	result, serveErr := sequencer.ServeSegment(r.Context(), backend, a, req, emit)
	logRequestPhase(h.logger, "dispatcher: agent run completed", r,
		zap.Int64("duration_ms", time.Since(segmentStart).Milliseconds()), zap.Bool("success", serveErr == nil && outcome.Load().(string) != "cancelled" && outcome.Load().(string) != "error"), zap.String("outcome", outcome.Load().(string)))
	if serveErr != nil {
		setAgentOperationExtension(r.Context(), a, "turn", req.SessionID, "error")
		code, _ := agentexecution.ErrorCodeOf(serveErr)
		if !result.Started {
			usage.SpanFromContext(r.Context()).AddAnnotation("error_type", string(code))
			return writeRuntimePreStreamError(w, r, serveErr)
		}
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", string(code))
	}
	if serveErr == nil || outcome.Load().(string) == "cancelled" {
		setAgentOperationExtension(r.Context(), a, "turn", req.SessionID, outcome.Load().(string))
	}
	return nil
}

func (h *Handler) serveAgentPermission(w http.ResponseWriter, r *http.Request, backend agentexecution.Backend, a agentpkg.Agent, caps agentexecution.Capabilities) error {
	resolver, ok := backend.(agentexecution.PermissionResolver)
	// Route-scoped /permission resolves a pending request while its original
	// turn stream stays active. A new_stream backend (builtin) continues its
	// permission decision on POST /turn, so this operation stays fail-closed
	// there until a separate permission-contract decision changes it (§6.5).
	if !ok || !caps.Permissions.Interactive || caps.Permissions.ResumeMode != agentexecution.PermissionResumeActiveStream {
		return writeAgentRuntimePreStreamError(w, r, a, "permission", "", agentexecution.NewError(agentexecution.ErrorCapabilityNotSupported, "permission resolution is not supported on this route"))
	}
	var decision agentexecution.PermissionDecision
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, MaxACPRequestBodyBytes)
	}
	if err := json.NewDecoder(r.Body).Decode(&decision); err != nil {
		setAgentOperationExtension(r.Context(), a, "permission", "", "error")
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", string(agentexecution.ErrorInvalidRequest))
		return httpjson.Error(w, RequestBodyErrorStatus(err, http.StatusBadRequest), fmt.Sprintf("decode request: %v", err))
	}
	decision.RequestID = strings.TrimSpace(decision.RequestID)
	decision.Outcome = strings.TrimSpace(decision.Outcome)
	if a.Runtime.Type == agentpkg.RuntimeTypeACP {
		usage.SpanFromContext(r.Context()).SetExtension(usage.ACPExtension{PermissionRequestID: decision.RequestID})
	} else {
		decision.OptionID = strings.TrimSpace(decision.OptionID)
		if a.Runtime.Type == agentpkg.RuntimeTypeBuiltin {
			usage.SpanFromContext(r.Context()).SetExtension(usage.BuiltinExtension{PermissionRequestID: decision.RequestID})
		}
	}
	if err := resolver.ResolvePermission(agentexecution.WithPermissionSource(r.Context(), "agent_route"), a, decision); err != nil {
		setAgentOperationExtension(r.Context(), a, "permission", "", "error")
		public := agentexecution.PublicError(err)
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", string(public.ErrorType))
		return httpjson.Write(w, agentexecution.HTTPStatus(err), public)
	}
	setAgentOperationExtension(r.Context(), a, "permission", "", "success")
	return httpjson.Write(w, http.StatusOK, map[string]string{"status": "resolved"})
}

func writeAgentRuntimePreStreamError(w http.ResponseWriter, r *http.Request, a agentpkg.Agent, operation, sessionID string, err error) error {
	setAgentOperationExtension(r.Context(), a, operation, sessionID, "error")
	return writeRuntimePreStreamError(w, r, err)
}

func setAgentOperationExtension(ctx context.Context, a agentpkg.Agent, operation, sessionID, resultStatus string) {
	span := usage.SpanFromContext(ctx)
	switch a.Runtime.Type {
	case agentpkg.RuntimeTypeACP:
		launcherID := ""
		if a.Runtime.ACP != nil {
			launcherID = a.Runtime.ACP.Launcher
		}
		span.SetExtension(usage.ACPExtension{
			LauncherID: launcherID, Operation: operation, SessionID: strings.TrimSpace(sessionID), ResultStatus: resultStatus,
		})
	case agentpkg.RuntimeTypeBuiltin:
		span.SetExtension(usage.BuiltinExtension{Operation: operation, SessionID: strings.TrimSpace(sessionID), ResultStatus: resultStatus})
	}
}

func observeAgentACPEvents(ctx context.Context, next agentexecution.EventSink, counts map[string]int) agentexecution.EventSink {
	return func(ev agentexecution.TurnEvent) error {
		name := strings.TrimSpace(ev.Event)
		if name == "" {
			name = agentexecution.EventDelta
		}
		counts[name]++
		ext := usage.ACPExtension{EventCounts: counts}
		if ev.SessionID != "" {
			ext.SessionID = ev.SessionID
		}
		if ev.RequestID != "" && name == agentexecution.EventPermission {
			ext.PermissionRequestID = ev.RequestID
		}
		if name == agentexecution.EventUsage && len(ev.Data) > 0 {
			ext.UsageJSON = string(ev.Data)
		}
		usage.SpanFromContext(ctx).SetExtension(ext)
		return next(ev)
	}
}

func (h *Handler) serveAgentSessions(w http.ResponseWriter, r *http.Request, backend agentexecution.Backend, a agentpkg.Agent, caps agentexecution.Capabilities) error {
	lister, ok := backend.(agentexecution.SessionLister)
	if !ok || (!caps.Sessions.List && !caps.Sessions.DiscoveryPending) {
		return writeAgentRuntimePreStreamError(w, r, a, "sessions", "", agentexecution.NewError(agentexecution.ErrorCapabilityNotSupported, "session listing is not supported on this route"))
	}
	result, err := lister.ListSessions(r.Context(), a, agentexecution.ListSessionsRequest{
		CWD:    strings.TrimSpace(r.URL.Query().Get("cwd")),
		Cursor: strings.TrimSpace(r.URL.Query().Get("cursor")),
	})
	if err != nil {
		return writeAgentRuntimePreStreamError(w, r, a, "sessions", "", err)
	}
	setAgentOperationExtension(r.Context(), a, "sessions", "", "success")
	return httpjson.Write(w, http.StatusOK, result)
}

func (h *Handler) serveAgentTranscript(w http.ResponseWriter, r *http.Request, backend agentexecution.Backend, a agentpkg.Agent, sessionID string, caps agentexecution.Capabilities) error {
	loader, ok := backend.(agentexecution.TranscriptLoader)
	if !ok || (!caps.Sessions.Transcript && !caps.Sessions.DiscoveryPending) {
		return writeAgentRuntimePreStreamError(w, r, a, "transcript", sessionID, agentexecution.NewError(agentexecution.ErrorCapabilityNotSupported, "transcript loading is not supported on this route"))
	}
	result, err := loader.LoadTranscript(r.Context(), a, agentexecution.TranscriptRequest{
		SessionID: sessionID,
		CWD:       strings.TrimSpace(r.URL.Query().Get("cwd")),
	})
	if err != nil {
		return writeAgentRuntimePreStreamError(w, r, a, "transcript", sessionID, err)
	}
	setAgentOperationExtension(r.Context(), a, "transcript", sessionID, "success")
	return httpjson.Write(w, http.StatusOK, result)
}

// agentSSESink writes common-envelope turn events as SSE frames. Headers are
// written lazily on the first event so pre-stream failures still return real
// HTTP status codes. Unlike the legacy ACP/builtin sinks, it emits the
// runtime-neutral envelope unchanged: agent_id, run_id, sequence, and
// segment_index stay on the wire.
type agentSSESink struct {
	w       http.ResponseWriter
	flusher ResponseFlusher
	started bool
}

func newAgentSSESink(w http.ResponseWriter) *agentSSESink {
	return &agentSSESink{w: w, flusher: NewResponseFlusher(w)}
}

func (s *agentSSESink) emit(ev agentexecution.TurnEvent) error {
	if !s.started {
		s.w.Header().Set("Content-Type", "text/event-stream")
		s.w.Header().Set("Cache-Control", "no-cache")
		s.w.Header().Set("Connection", "keep-alive")
		s.w.WriteHeader(http.StatusOK)
		s.started = true
	}
	name := strings.TrimSpace(ev.Event)
	if name == "" {
		name = agentexecution.EventDelta
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, payload); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}
