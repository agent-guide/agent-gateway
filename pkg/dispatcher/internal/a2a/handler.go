package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/httpjson"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	a2acard "github.com/agent-guide/agent-gateway/pkg/a2a/card"
	a2ajsonrpc "github.com/agent-guide/agent-gateway/pkg/a2a/jsonrpc"
	a2aproxy "github.com/agent-guide/agent-gateway/pkg/a2a/proxy"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	"github.com/agent-guide/agent-gateway/pkg/agent/runtimebackend"
	agentroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
)

type endpoint uint8

const (
	endpointUnknown endpoint = iota
	endpointCard
	endpointJSONRPC
)

func matchPath(path string) (endpoint, string) {
	switch path {
	case "/.well-known/agent-card.json":
		return endpointCard, http.MethodGet
	case "/":
		return endpointJSONRPC, http.MethodPost
	default:
		return endpointUnknown, ""
	}
}

// RequiresAdmission identifies a JSON-RPC POST after the route prefix is removed.
// Card discovery and requests rejected on path or method bypass admission.
func RequiresAdmission(method, path string) bool {
	target, allowedMethod := matchPath(path)
	return target == endpointJSONRPC && method == allowedMethod
}

type handler struct {
	agents   *agentpkg.Manager
	runtimes *runtimebackend.HTTPRuntimeManager
}

// Serve handles native A2A HTTP ingress for a resolved Agent route.
func Serve(w http.ResponseWriter, r *http.Request, route *agentroutepkg.AgentRouteConfig, agents *agentpkg.Manager, runtimes *runtimebackend.HTTPRuntimeManager) error {
	target, allowedMethod := matchPath(r.URL.Path)
	if target == endpointUnknown {
		return httpjson.Error(w, http.StatusNotFound, "not found")
	}
	if r.Method != allowedMethod {
		w.Header().Set("Allow", allowedMethod)
		return httpjson.Error(w, http.StatusMethodNotAllowed, "method not allowed")
	}

	h := handler{agents: agents, runtimes: runtimes}
	if target == endpointJSONRPC {
		return h.serveA2ARequest(w, r, route)
	}
	return h.serveA2ACard(w, r, route)
}

func (h *handler) serveA2ACard(w http.ResponseWriter, r *http.Request, route *agentroutepkg.AgentRouteConfig) error {
	a, target, status := h.resolveA2ATarget(route)
	if status != 0 {
		message := "agent route not found"
		if status == http.StatusServiceUnavailable {
			message = "agent runtime is not ready"
		}
		return httpjson.Error(w, status, message)
	}
	setA2AOperationExtension(r.Context(), a, "card")
	publicURL := a2aPublicRouteURL(r, route)
	card, err := a2acard.RewritePublicCard(target.CardTemplate, publicURL, target.Interface.Tenant, route.AuthPolicy.RequireVirtualKey)
	if err != nil {
		return httpjson.Error(w, http.StatusServiceUnavailable, "agent runtime is not ready")
	}
	w.Header().Set("Cache-Control", "no-store")
	return httpjson.Write(w, http.StatusOK, card)
}

func (h *handler) serveA2ARequest(w http.ResponseWriter, r *http.Request, route *agentroutepkg.AgentRouteConfig) error {
	if err := validateA2AContentType(r.Header.Get("Content-Type")); err != nil {
		return httpjson.Error(w, http.StatusUnsupportedMediaType, "unsupported media type")
	}
	if r.ContentLength > a2aproxy.MaxBodyBytes {
		return httpjson.Error(w, http.StatusRequestEntityTooLarge, "request body too large")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, a2aproxy.MaxBodyBytes+1))
	if err != nil {
		return httpjson.Error(w, http.StatusBadRequest, "failed to read request body")
	}
	if int64(len(body)) > a2aproxy.MaxBodyBytes {
		return httpjson.Error(w, http.StatusRequestEntityTooLarge, "request body too large")
	}
	meta, inspectErr := a2ajsonrpc.InspectRequest(body)
	if inspectErr != nil && !a2ajsonrpc.IsInvalidParams(inspectErr) {
		if !json.Valid(body) {
			return writeA2AError(r.Context(), w, nil, false, -32700, "Parse error")
		}
		return writeA2AError(r.Context(), w, nil, false, -32600, "Invalid Request")
	}
	if meta.Notification {
		span := usage.SpanFromContext(r.Context())
		span.AddAnnotation("error_type", "a2a_notification_rejected")
		if marker, ok := w.(interface{ MarkFailed() }); ok {
			marker.MarkFailed()
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	streaming := meta.Method == a2ajsonrpc.MethodSendStreamingMessage
	if len(bytes.TrimSpace(meta.ID)) == 0 || bytes.Equal(bytes.TrimSpace(meta.ID), []byte("null")) {
		return writeA2AError(r.Context(), w, nil, streaming, -32600, "Invalid Request")
	}
	if err := a2ajsonrpc.ValidateServiceVersion(r.Header, r.URL.Query()); err != nil {
		return writeA2AError(r.Context(), w, meta.ID, streaming, -32009, "Version not supported")
	}
	if !a2ajsonrpc.AllowedMethod(meta.Method) {
		return writeA2AError(r.Context(), w, meta.ID, streaming, -32601, "Method not found")
	}
	if inspectErr != nil {
		return writeA2AError(r.Context(), w, meta.ID, streaming, -32602, "Invalid params")
	}
	if meta.EmbeddedPushConfig {
		return writeA2AError(r.Context(), w, meta.ID, streaming, -32602, "Invalid params")
	}
	a, target, _ := h.resolveA2ATarget(route)
	if a.ID == "" || target == nil {
		return writeA2AError(r.Context(), w, meta.ID, streaming, -32000, "Server error")
	}
	if err := a2ajsonrpc.ValidateTenant(meta, target.Interface.Tenant); err != nil {
		return writeA2AError(r.Context(), w, meta.ID, streaming, -32602, "Invalid params")
	}
	setA2AOperationExtension(r.Context(), a, meta.Method)
	resp, err := target.Proxy.Do(r.Context(), r, body, meta)
	if err != nil {
		if a2aproxy.IsInvalidResponse(err) {
			return writeA2AError(r.Context(), w, meta.ID, streaming, -32006, "Invalid agent response")
		}
		return writeA2AError(r.Context(), w, meta.ID, streaming, -32000, "Server error")
	}
	defer resp.Close()
	baseHeaders := w.Header().Clone()
	a2aproxy.CopyHeaders(w.Header(), resp.Header)
	if !resp.Streaming {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(resp.Buffered)))
		w.WriteHeader(http.StatusOK)
		_, err = w.Write(resp.Buffered)
		return err
	}
	streamWriter := &a2aStreamWriter{ResponseWriter: w}
	if err := a2aproxy.CopyStream(streamWriter, resp.Body, meta.ID); err != nil {
		if streamWriter.written == 0 {
			replaceA2AHeaders(w.Header(), baseHeaders)
			if a2aproxy.IsInvalidResponse(err) {
				return writeA2AError(r.Context(), w, meta.ID, streaming, -32006, "Invalid agent response")
			}
			return writeA2AError(r.Context(), w, meta.ID, streaming, -32000, "Server error")
		}
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", "a2a_stream_failed")
		if marker, ok := w.(interface{ MarkFailed() }); ok {
			marker.MarkFailed()
		}
		return err
	}
	return nil
}

type a2aStreamWriter struct {
	http.ResponseWriter
	written int64
}

func (w *a2aStreamWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *a2aStreamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func replaceA2AHeaders(dst, source http.Header) {
	for name := range dst {
		dst.Del(name)
	}
	for name, values := range source {
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func (h *handler) resolveA2ATarget(route *agentroutepkg.AgentRouteConfig) (agentpkg.Agent, *runtimebackend.HTTPProxyTarget, int) {
	if route == nil || h.agents == nil {
		return agentpkg.Agent{}, nil, http.StatusNotFound
	}
	a, ok := h.agents.GetSnapshot(route.AgentID)
	if !ok {
		return agentpkg.Agent{}, nil, http.StatusNotFound
	}
	if a.Disabled || a.Runtime.Type != agentpkg.RuntimeTypeHTTP || a.Runtime.HTTP == nil || a.Runtime.HTTP.Protocol != "a2a" {
		return a, nil, http.StatusServiceUnavailable
	}
	manager := h.runtimes
	if manager == nil {
		return a, nil, http.StatusServiceUnavailable
	}
	target, err := manager.ResolveProxyTarget(a.ID)
	if err != nil {
		return a, nil, http.StatusServiceUnavailable
	}
	return a, target, 0
}

func a2aPublicRouteURL(r *http.Request, route *agentroutepkg.AgentRouteConfig) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	path := strings.TrimSpace(route.MatchPolicy.PathPrefix)
	if path == "" {
		path = "/"
	} else if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if path != "/" {
		path = strings.TrimRight(path, "/")
	}
	authority := strings.TrimSpace(r.Host)
	if authority == "" {
		authority = route.MatchPolicy.Host
	}
	return scheme + "://" + authority + path
}

func validateA2AContentType(value string) error {
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return fmt.Errorf("invalid Content-Type")
	}
	if len(params) == 0 {
		return nil
	}
	charset, ok := params["charset"]
	if len(params) != 1 || !ok || !strings.EqualFold(charset, "utf-8") {
		return fmt.Errorf("unsupported Content-Type parameters")
	}
	return nil
}

type a2aErrorEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeA2AError(ctx context.Context, w http.ResponseWriter, id json.RawMessage, streaming bool, code int, message string) error {
	usage.SpanFromContext(ctx).AddAnnotation("error_type", a2aErrorType(code))
	if marker, ok := w.(interface{ MarkFailed() }); ok {
		marker.MarkFailed()
	}
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	envelope := a2aErrorEnvelope{JSONRPC: a2ajsonrpc.Version, ID: id}
	envelope.Error.Code, envelope.Error.Message = code, message
	payload, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if streaming {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, err = fmt.Fprintf(w, "data: %s\n\n", payload)
		if flushErr := http.NewResponseController(w).Flush(); err == nil && flushErr != nil {
			err = flushErr
		}
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(payload)
	return err
}

func a2aErrorType(code int) string {
	switch code {
	case -32700:
		return "a2a_parse_error"
	case -32600:
		return "a2a_invalid_request"
	case -32009:
		return "a2a_version_not_supported"
	case -32601:
		return "a2a_method_not_found"
	case -32602:
		return "a2a_invalid_params"
	case -32000:
		return "a2a_server_error"
	case -32006:
		return "a2a_invalid_agent_response"
	default:
		return "a2a_request_rejected"
	}
}

func setA2AOperationExtension(ctx context.Context, a agentpkg.Agent, operation string) {
	span := usage.SpanFromContext(ctx)
	span.SetExtension(usage.CommonExtension{AgentID: a.ID, RuntimeType: a.Runtime.Type})
	span.AddAnnotation("a2a_operation", operation)
}
