package at

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/agent-guide/agent-gateway/internal/httpjson"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/internal/strictjson"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/internal/dispatchhttp"
	"github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
	"go.uber.org/zap"
)

const maxRequestBodyBytes = 4 << 20

type handler struct {
	agents   *agentpkg.Manager
	backends *agentexecution.Registry
	logger   *zap.Logger
}

// Serve handles AT ingress for a resolved route. An unmatched path is left to
// the dispatcher so the next middleware receives the original request.
func Serve(w http.ResponseWriter, r *http.Request, route *agentroute.AgentRouteConfig, agents *agentpkg.Manager, backends *agentexecution.Registry, logger *zap.Logger) (bool, error) {
	target := matchEndpoint(r.URL.Path)
	if target.method == "" {
		return false, nil
	}

	h := handler{agents: agents, backends: backends, logger: logger}
	return true, h.serve(w, r, route, target)
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, route *agentroute.AgentRouteConfig, target endpoint) error {
	// The Agent definition comes from the manager's immutable generation
	// snapshot; per-request dispatch must not read the config store.
	if h.agents == nil {
		return dispatchhttp.WriteError(h.logger, w, r, http.StatusServiceUnavailable, "dispatch agent request", "", "internal_error", fmt.Errorf("agent manager is not configured"),
			zap.String("protocol", string(route.Protocol)), zap.String("route_id", route.ID), zap.String("model", ""))
	}
	if err := h.agents.CheckExecutionID(route.AgentID); err != nil {
		return writeRuntimePreStreamError(w, r, agentexecution.NewError(agentexecution.ErrorBackendUnavailable, err.Error()))
	}
	a, ok := h.agents.GetSnapshot(route.AgentID)
	if !ok {
		return writeRuntimePreStreamError(w, r, agentexecution.NewError(agentexecution.ErrorAgentNotFound, "agent not found"))
	}
	if err := h.agents.CheckExecution(a); err != nil {
		return writeRuntimePreStreamError(w, r, agentexecution.NewError(agentexecution.ErrorBackendUnavailable, err.Error()))
	}
	operation, sessionID := target.operation, target.sessionID
	// Record the typed operation identity as soon as the target Agent is known,
	// but do not declare success until the selected operation completes.
	setAgentOperationExtension(r.Context(), a, operation, sessionID, "")
	if a.Disabled {
		return writeAgentRuntimePreStreamError(w, r, a, operation, sessionID, agentexecution.NewError(agentexecution.ErrorAgentDisabled, "agent is disabled"))
	}
	backend, err := h.backends.Resolve(a.Runtime.Type)
	if err != nil {
		return writeAgentRuntimePreStreamError(w, r, a, operation, sessionID, err)
	}
	caps, err := backend.Capabilities(r.Context(), a)
	if err != nil {
		return writeAgentRuntimePreStreamError(w, r, a, operation, sessionID, err)
	}
	if !caps.Executable {
		return writeAgentRuntimePreStreamError(w, r, a, operation, sessionID, agentexecution.NewError(agentexecution.ErrorRuntimeNotExecutable, "agent runtime is not executable"))
	}
	if r.Method != target.method {
		setAgentOperationExtension(r.Context(), a, operation, sessionID, "error")
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", "method_not_allowed")
		return httpjson.Error(w, http.StatusMethodNotAllowed, "method not allowed")
	}

	switch operation {
	case "turn":
		return h.serveAgentTurn(w, r, backend, a)
	case "permission":
		return serveAgentPermission(w, r, backend, a, caps)
	case "sessions":
		return serveAgentSessions(w, r, backend, a, caps)
	case "transcript":
		return serveAgentTranscript(w, r, backend, a, sessionID, caps)
	default:
		return httpjson.Error(w, http.StatusNotFound, "not found")
	}
}

type endpoint struct {
	operation string
	method    string
	sessionID string
}

func matchEndpoint(path string) endpoint {
	switch path {
	case "/turn":
		return endpoint{operation: "turn", method: http.MethodPost}
	case "/permission":
		return endpoint{operation: "permission", method: http.MethodPost}
	case "/sessions":
		return endpoint{operation: "sessions", method: http.MethodGet}
	}
	if !strings.HasPrefix(path, "/sessions/") || !strings.HasSuffix(path, "/transcript") {
		return endpoint{}
	}
	// URL.Path has already been decoded by net/http. Keep literal percent
	// sequences in the session ID when passing it to the backend.
	id := strings.TrimSuffix(strings.TrimPrefix(path, "/sessions/"), "/transcript")
	id = strings.TrimSpace(strings.Trim(id, "/"))
	if id == "" || strings.Contains(id, "/") {
		return endpoint{}
	}
	return endpoint{operation: "transcript", method: http.MethodGet, sessionID: id}
}

// Read through EOF before decoding so malformed input and unknown lengths
// cannot hide a body limit violation behind an ordinary JSON error.
func readAgentBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body := r.Body
	if body == nil {
		body = http.NoBody
	}
	return io.ReadAll(http.MaxBytesReader(w, body, maxRequestBodyBytes))
}

func (h *handler) serveAgentTurn(w http.ResponseWriter, r *http.Request, backend agentexecution.Backend, a agentpkg.Agent) error {
	raw, err := readAgentBody(w, r)
	// Builtin turns have a closed schema. Check the entire envelope so a
	// repeated permission or nested outcome cannot replace a prior decision.
	// Other runtimes may have case-sensitive maps in options.runtime.
	if err == nil && a.Runtime.Type == agentpkg.RuntimeTypeBuiltin {
		err = strictjson.ValidateStruct(raw, maxRequestBodyBytes, 64)
	}
	if err != nil {
		setAgentOperationExtension(r.Context(), a, "turn", "", "error")
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", string(agentexecution.ErrorInvalidRequest))
		return httpjson.Error(w, dispatchhttp.RequestBodyErrorStatus(err, http.StatusBadRequest), "invalid request")
	}
	// The AgentRouteConfig wire accepts only the common fields plus the versioned
	// options envelope; unknown top-level, envelope, or selected-runtime
	// fields fail with unsupported_option instead of being ignored (§6.5).
	req, err := agentexecution.DecodeTurnRequest(bytes.NewReader(raw))
	if err != nil {
		return writeAgentRuntimePreStreamError(w, r, a, "turn", "", err)
	}
	req.Input = strings.TrimSpace(req.Input)
	requestedSessionID := req.SessionID
	if a.Runtime.Type == agentpkg.RuntimeTypeACP {
		var opts struct {
			ThreadID        string            `json:"thread_id"`
			CWD             string            `json:"cwd"`
			Model           string            `json:"model"`
			FreshSession    bool              `json:"fresh_session"`
			ConfigOverrides map[string]string `json:"config_overrides"`
		}
		if err := agentexecution.DecodeRuntimeOptions(req.Options.Runtime, &opts); err == nil {
			if opts.FreshSession {
				// The old ID is only a proof of ownership until the adapter binds a new session.
				requestedSessionID = ""
			}
			usage.SpanFromContext(r.Context()).SetExtension(usage.ACPExtension{
				ThreadID: strings.TrimSpace(opts.ThreadID), SessionID: strings.TrimSpace(requestedSessionID),
				FreshSession: usage.Bool(opts.FreshSession),
			})
		}
	}
	if req.Input == "" && req.Permission == nil {
		return writeAgentRuntimePreStreamError(w, r, a, "turn", requestedSessionID, agentexecution.NewError(agentexecution.ErrorInvalidRequest, "input or permission is required"))
	}
	operation := "turn"
	if a.Runtime.Type == agentpkg.RuntimeTypeBuiltin && req.Permission != nil {
		operation = "resume"
	}
	sequencer, err := agentexecution.NewTurnSequencer(r.Context(), backend, a, req)
	if err != nil {
		return writeAgentRuntimePreStreamError(w, r, a, operation, requestedSessionID, err)
	}
	req.RunID = sequencer.RunID()
	r = r.WithContext(bindRuntimeRequestContext(r.Context(), a.ID, a.Runtime.Type, req.RunID, requestedSessionID, permissionRequestID(req.Permission)))
	usage.SpanFromContext(r.Context()).SetExtension(usage.CommonExtension{AgentID: a.ID, RuntimeType: a.Runtime.Type, RunID: req.RunID})
	dispatchhttp.LogRequestPhase(h.logger, "dispatcher: agent run initialized", r)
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
					if a.Runtime.Type == agentpkg.RuntimeTypeBuiltin {
						outcome.Store("interrupted")
					} else {
						outcome.Store("permission_required")
					}
				}
			}
		}
		return next(ev)
	}
	segmentStart := time.Now()
	result, serveErr := sequencer.ServeSegment(r.Context(), backend, a, req, emit)
	status := outcome.Load().(string)
	if serveErr != nil && status != "cancelled" {
		status = "error"
	}
	success := status != "cancelled" && status != "error"
	dispatchhttp.LogRequestPhase(h.logger, "dispatcher: agent run completed", r,
		zap.Int64("duration_ms", time.Since(segmentStart).Milliseconds()), zap.Bool("success", success), zap.String("outcome", status))
	// Keep the ACP session ID published by the backend when a fresh
	// session replaces the one requested at dispatch.
	sessionID := req.SessionID
	if a.Runtime.Type == agentpkg.RuntimeTypeACP {
		sessionID = ""
	}
	setAgentOperationExtension(r.Context(), a, operation, sessionID, status)
	if !success {
		code, ok := agentexecution.ErrorCodeOf(serveErr)
		if !ok {
			code = agentexecution.ErrorTurnFailed
			if status == "cancelled" {
				code = agentexecution.ErrorTurnCancelled
			}
		}
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", string(code))
		if !result.Started {
			return writeRuntimePreStreamError(w, r, serveErr)
		}
		// Once SSE has committed HTTP 200, the recorder needs the terminal
		// outcome to classify the interaction independently of that status.
		if marker, ok := w.(interface{ MarkFailed() }); ok {
			marker.MarkFailed()
		}
	}
	return nil
}

func serveAgentPermission(w http.ResponseWriter, r *http.Request, backend agentexecution.Backend, a agentpkg.Agent, caps agentexecution.Capabilities) error {
	resolver, ok := backend.(agentexecution.PermissionResolver)
	// Route-scoped /permission resolves a pending request while its original
	// turn stream stays active. A new_stream backend (builtin) continues its
	// permission decision on POST /turn, so this operation stays fail-closed
	// there until a separate permission-contract decision changes it (§6.5).
	if !ok || !caps.Permissions.Interactive || caps.Permissions.ResumeMode != agentexecution.PermissionResumeActiveStream {
		return writeAgentRuntimePreStreamError(w, r, a, "permission", "", agentexecution.NewError(agentexecution.ErrorCapabilityNotSupported, "permission resolution is not supported on this route"))
	}
	payload, err := readAgentBody(w, r)
	var decision *agentexecution.PermissionDecision
	if err == nil {
		err = strictjson.DecodeStruct(payload, &decision, maxRequestBodyBytes, 64)
	}
	if err != nil || decision == nil {
		setAgentOperationExtension(r.Context(), a, "permission", "", "error")
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", string(agentexecution.ErrorInvalidRequest))
		return httpjson.Error(w, dispatchhttp.RequestBodyErrorStatus(err, http.StatusBadRequest), "invalid permission decision")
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
	if err := resolver.ResolvePermission(agentexecution.WithPermissionSource(r.Context(), "agent_route"), a, *decision); err != nil {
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

func serveAgentSessions(w http.ResponseWriter, r *http.Request, backend agentexecution.Backend, a agentpkg.Agent, caps agentexecution.Capabilities) error {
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

func serveAgentTranscript(w http.ResponseWriter, r *http.Request, backend agentexecution.Backend, a agentpkg.Agent, sessionID string, caps agentexecution.Capabilities) error {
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
	flusher *http.ResponseController
	started bool
}

func newAgentSSESink(w http.ResponseWriter) *agentSSESink {
	return &agentSSESink{w: w, flusher: http.NewResponseController(w)}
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
	// A buffered write can succeed even when the client disconnects. Propagate
	// transport failures so the backend retires undelivered approvals.
	if err := s.flusher.Flush(); !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}
