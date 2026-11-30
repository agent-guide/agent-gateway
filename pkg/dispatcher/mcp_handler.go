package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/httpjson"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/internal/statuserr"
	connectorpkg "github.com/agent-guide/agent-gateway/pkg/connector"
	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
	connectormcp "github.com/agent-guide/agent-gateway/pkg/connector/mcp"
	"github.com/agent-guide/agent-gateway/pkg/gateway/mcproute"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"
)

func (h *Handler) dispatchMCP(w http.ResponseWriter, r *http.Request, next NextHandler, cfg routecore.RouteConfig) error {
	if !h.mcpEnabled {
		return serveNextOrNotFound(next, w, r)
	}

	serviceManager := h.gateway.ConnectorManager()
	if serviceManager == nil {
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", http.StatusServiceUnavailable, w, r, "dispatch mcp route", "mcp dispatcher is not configured", fmt.Errorf("mcp dispatcher is not configured"))
	}

	routeResolver := h.gateway.MCPRouteResolver()
	if routeResolver == nil {
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", http.StatusServiceUnavailable, w, r, "resolve mcp route", "route resolver is not configured", fmt.Errorf("route resolver is not configured"))
	}
	route, err := routeResolver.Resolve(r.Context(), cfg)
	if err != nil {
		status := statuserr.StatusCode(err, http.StatusBadGateway)
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", status, w, r, "resolve mcp route", "failed to resolve mcp route", err)
	}
	if route == nil {
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", http.StatusServiceUnavailable, w, r, "resolve mcp route", "mcp route is not configured", fmt.Errorf("mcp route %q is not configured", cfg.ID))
	}
	logRequestPhase(h.logger, "dispatcher: mcp route resolved", r,
		zap.String("route_id", route.ID),
		zap.String("service_id", route.ConnectorID),
		zap.String("path_prefix", route.MatchPolicy.PathPrefix),
	)

	return h.dispatchJSONRPC(w, r, route)
}

func (h *Handler) dispatchJSONRPC(w http.ResponseWriter, r *http.Request, route *mcproute.MCPRoute) error {
	if route == nil {
		return WriteDispatchError(h.logger, string(routecore.RouteProtocolMCP), "", "", http.StatusServiceUnavailable, w, r, "dispatch json-rpc request", "mcp route is not configured", fmt.Errorf("mcp route is nil"))
	}
	if r.Method != http.MethodPost {
		return httpjson.Error(w, http.StatusMethodNotAllowed, "method not allowed")
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, MaxMCPRequestBodyBytes)
	}

	serviceManager := h.gateway.ConnectorManager()
	if serviceManager == nil {
		return WriteDispatchError(h.logger, string(route.Protocol), route.ID, "", http.StatusServiceUnavailable, w, r, "dispatch json-rpc request", "mcp dispatcher is not configured", fmt.Errorf("mcp dispatcher is not configured"))
	}

	body, readErr := io.ReadAll(io.LimitReader(r.Body, MaxMCPRequestBodyBytes+1))
	if readErr != nil {
		return writeMCPError(w, nil, RequestBodyErrorStatus(readErr, http.StatusBadRequest), jsonrpc.CodeParseError, "invalid MCP body")
	}
	msg, code, err := decodeMCPRequest(body)
	if err != nil {
		return writeMCPError(w, msg.ID, RequestBodyErrorStatus(err, http.StatusBadRequest), code, err.Error())
	}
	logRequestPhase(h.logger, "dispatcher: mcp json-rpc request", r,
		zap.String("route_id", route.ID),
		zap.String("service_id", route.ConnectorID),
		zap.String("jsonrpc_method", strings.TrimSpace(msg.Method)),
		zap.Bool("is_notification", isNotification(msg)),
		zap.Bool("has_request_id", msg.ID != nil),
	)
	usage.SpanFromContext(r.Context()).SetExtension(usage.MCPExtension{
		RequestID: jsonRPCIDString(msg.ID),
		ServiceID: route.ConnectorID,
		Method:    strings.TrimSpace(msg.Method),
	})
	if isNotification(msg) {
		return h.dispatchNotification(w, r, route, msg)
	}
	var upstreamErr error
	requestCtx, finishRequest := h.beginRequest(r.Context(), route, msg)
	defer func() { finishRequest(upstreamErr) }()

	switch msg.Method {
	case "initialize":
		logRequestPhase(h.logger, "dispatcher: mcp initialize upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
		)
		result, err := serviceManager.Initialize(requestCtx, route.ConnectorID)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		logRequestPhase(h.logger, "dispatcher: mcp initialize completed", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
		)
		return writeMCPResult(w, msg.ID, ingressInitializeResult(result, msg.Params))
	case "ping":
		return writeMCPResult(w, msg.ID, map[string]any{})
	case "roots/list":
		return writeMCPResult(w, msg.ID, map[string]any{"roots": []any{}})
	case "tools/list":
		cursor, err := stringParamFromParams(msg.Params, "cursor", false)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		logRequestPhase(h.logger, "dispatcher: mcp tools/list upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
			zap.String("cursor", cursor),
		)
		result, err := serviceManager.ListToolsPage(requestCtx, route.ConnectorID, cursor)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		return writeMCPResult(w, msg.ID, result)
	case "resources/list":
		cursor, err := stringParamFromParams(msg.Params, "cursor", false)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		logRequestPhase(h.logger, "dispatcher: mcp resources/list upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
			zap.String("cursor", cursor),
		)
		result, err := serviceManager.ListResourcesPage(requestCtx, route.ConnectorID, cursor)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		return writeMCPResult(w, msg.ID, result)
	case "resources/templates/list":
		cursor, err := stringParamFromParams(msg.Params, "cursor", false)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		logRequestPhase(h.logger, "dispatcher: mcp resource templates/list upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
			zap.String("cursor", cursor),
		)
		result, err := serviceManager.ListResourceTemplatesPage(requestCtx, route.ConnectorID, cursor)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		return writeMCPResult(w, msg.ID, result)
	case "prompts/list":
		cursor, err := stringParamFromParams(msg.Params, "cursor", false)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		logRequestPhase(h.logger, "dispatcher: mcp prompts/list upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
			zap.String("cursor", cursor),
		)
		result, err := serviceManager.ListPromptsPage(requestCtx, route.ConnectorID, cursor)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		return writeMCPResult(w, msg.ID, result)
	case "tools/call":
		params, err := objectParams(msg.Params)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		name, err := requiredStringParam(params, "name")
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		args, err := mapParam(params, "arguments")
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		argCount := len(args)
		ext := usage.MCPExtension{
			ToolName:     strings.TrimSpace(name),
			ArgCount:     usage.Int(argCount),
			ResultStatus: "success",
		}
		if captureMCPToolArgs(r.Context(), serviceManager, route.ConnectorID) {
			if data, err := json.Marshal(args); err == nil {
				ext.ToolArgsJSON = string(data)
			}
		}
		usage.SpanFromContext(r.Context()).SetExtension(ext)
		logRequestPhase(h.logger, "dispatcher: mcp tools/call upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
			zap.String("tool_name", strings.TrimSpace(name)),
		)
		progressCh := make(chan connectormcp.UpstreamProgress, 64)
		lease, err := serviceManager.Acquire(requestCtx, route.ConnectorID)
		var result *sdk.CallToolResult
		if err == nil {
			defer lease.Close()
			var outcome execution.CallOutcome
			outcome, err = lease.CallTool(requestCtx, execution.ToolCall{Name: strings.TrimSpace(name), Arguments: args, Progress: func(p execution.Progress) {
				select {
				case progressCh <- connectormcp.UpstreamProgress{ProgressToken: p.ProgressToken, Progress: p.Progress, Total: p.Total, Message: p.Message}:
				default:
				}
			}})
			result = outcome.Result
			ext.ConnectorType = lease.Descriptor().Type
			ext.HTTPExecution = outcome.HTTP
			if outcome.Failure != nil {
				ext.ResultStatus = "error"
				usage.SpanFromContext(r.Context()).AddAnnotation("error_type", outcome.Failure.Category)
			}
			usage.SpanFromContext(r.Context()).SetExtension(ext)
		}
		close(progressCh)
		h.drainUpstreamProgress(requestCtx, route, progressCh)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		if result != nil && result.IsError {
			upstreamErr = fmt.Errorf("tool execution failed")
			if usage.TransferFinishOwnership(r.Context()) {
				defer usage.SpanFromContext(r.Context()).Finish(usage.InteractionOutcome{Success: false, StatusCode: http.StatusOK})
			}
		}
		return writeMCPResult(w, msg.ID, result)
	case "resources/read":
		params, err := objectParams(msg.Params)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		uri, err := requiredStringParam(params, "uri")
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		usage.SpanFromContext(r.Context()).SetExtension(usage.MCPExtension{
			ResourceURI:  strings.TrimSpace(uri),
			ResultStatus: "success",
		})
		logRequestPhase(h.logger, "dispatcher: mcp resources/read upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
			zap.String("resource_uri", strings.TrimSpace(uri)),
		)
		progressCh := make(chan connectormcp.UpstreamProgress, 64)
		result, err := serviceManager.ReadResource(requestCtx, route.ConnectorID, strings.TrimSpace(uri), progressCh)
		close(progressCh)
		h.drainUpstreamProgress(requestCtx, route, progressCh)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		return writeMCPResult(w, msg.ID, result)
	case "prompts/get":
		params, err := objectParams(msg.Params)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		name, err := requiredStringParam(params, "name")
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		usage.SpanFromContext(r.Context()).SetExtension(usage.MCPExtension{
			PromptName:   strings.TrimSpace(name),
			ResultStatus: "success",
		})
		args, err := mapParam(params, "arguments")
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		logRequestPhase(h.logger, "dispatcher: mcp prompts/get upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
			zap.String("prompt_name", strings.TrimSpace(name)),
		)
		progressCh := make(chan connectormcp.UpstreamProgress, 64)
		result, err := serviceManager.GetPrompt(requestCtx, route.ConnectorID, strings.TrimSpace(name), args, progressCh)
		close(progressCh)
		h.drainUpstreamProgress(requestCtx, route, progressCh)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		return writeMCPResult(w, msg.ID, result)
	case "completion/complete":
		params, err := objectParams(msg.Params)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		ref, argument, args, err := decodeCompletionParams(params)
		if err != nil {
			return writeMCPError(w, msg.ID, http.StatusBadRequest, jsonrpc.CodeInvalidParams, err.Error())
		}
		usage.SpanFromContext(r.Context()).SetExtension(usage.MCPExtension{
			CompletionRefType:  strings.TrimSpace(ref.Type),
			CompletionArgument: strings.TrimSpace(argument.Name),
			ArgCount:           usage.Int(len(args)),
			ResultStatus:       "success",
		})
		logRequestPhase(h.logger, "dispatcher: mcp completion upstream", r,
			zap.String("route_id", route.ID),
			zap.String("service_id", route.ConnectorID),
			zap.String("completion_ref_type", ref.Type),
			zap.String("completion_argument_name", argument.Name),
		)
		result, err := serviceManager.Complete(requestCtx, route.ConnectorID, ref, argument, args)
		if err != nil {
			upstreamErr = err
			return h.writeRequestError(w, r, route, msg, err)
		}
		return writeMCPResult(w, msg.ID, result)
	default:
		return writeMCPError(w, msg.ID, http.StatusNotImplemented, jsonrpc.CodeMethodNotFound, fmt.Sprintf("mcp method %q is not implemented by this dispatcher", msg.Method))
	}
}

func ingressInitializeResult(upstream *sdk.InitializeResult, params any) *sdk.InitializeResult {
	version := connectormcp.ProtocolVersion
	if object, ok := params.(map[string]any); ok {
		requested, _ := object["protocolVersion"].(string)
		switch requested {
		case "2024-11-05", "2025-03-26", "2025-06-18", connectormcp.ProtocolVersion:
			version = requested
		}
	}
	capabilities := &sdk.ServerCapabilities{}
	if caps := upstream.Capabilities; caps != nil {
		if caps.Tools != nil {
			capabilities.Tools = &sdk.ToolCapabilities{}
		}
		if caps.Resources != nil {
			capabilities.Resources = &sdk.ResourceCapabilities{}
		}
		if caps.Prompts != nil {
			capabilities.Prompts = &sdk.PromptCapabilities{}
		}
		if caps.Completions != nil {
			capabilities.Completions = &sdk.CompletionCapabilities{}
		}
	}
	return &sdk.InitializeResult{
		ProtocolVersion: version,
		ServerInfo:      &sdk.Implementation{Name: "agent-gateway", Version: "dev"},
		Capabilities:    capabilities,
		Instructions:    upstream.Instructions,
	}
}

func (h *Handler) dispatchNotification(w http.ResponseWriter, r *http.Request, route *mcproute.MCPRoute, msg mcpRequest) error {
	switch msg.Method {
	case "notifications/initialized":
		serviceManager := h.gateway.ConnectorManager()
		if serviceManager == nil {
			return WriteDispatchError(h.logger, string(route.Protocol), route.ID, "", http.StatusServiceUnavailable, w, r, "dispatch mcp notification", "mcp dispatcher is not configured", fmt.Errorf("mcp dispatcher is not configured"))
		}
		if _, err := serviceManager.Initialize(r.Context(), route.ConnectorID); err != nil {
			return httpjson.Error(w, http.StatusBadGateway, err.Error())
		}
	case "notifications/cancelled":
		cancelled, err := h.handleCancelledNotification(route, msg.Params)
		if err != nil {
			return httpjson.Error(w, http.StatusBadRequest, err.Error())
		}
		if cancelled {
			w.WriteHeader(http.StatusAccepted)
			return nil
		}
	case "notifications/progress":
		if err := h.handleProgressNotification(route, msg.Params); err != nil {
			return httpjson.Error(w, http.StatusBadRequest, err.Error())
		}
	case "notifications/message":
	default:
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}

func (h *Handler) beginRequest(parent context.Context, route *mcproute.MCPRoute, msg mcpRequest) (context.Context, func(error)) {
	registry := h.mcpRuntimeRegistry()
	if registry == nil || route == nil || msg.ID == nil {
		return parent, func(error) {}
	}
	return registry.BeginRequest(
		parent,
		resolvedRouteID(route),
		msg.ID,
		strings.TrimSpace(msg.Method),
		extractProgressToken(msg.Params),
	)
}

// drainUpstreamProgress reads all buffered upstream progress notifications and
// stores them in the runtime registry so they are visible via the admin API.
func (h *Handler) drainUpstreamProgress(ctx context.Context, route *mcproute.MCPRoute, ch <-chan connectormcp.UpstreamProgress) {
	registry := h.mcpRuntimeRegistry()
	if registry == nil || route == nil {
		return
	}
	routeID := resolvedRouteID(route)
	for n := range ch {
		registry.StoreRequestProgress(ctx, routeID, n.ProgressToken, n.Progress, n.Total, n.Message)
	}
}

func (h *Handler) handleCancelledNotification(route *mcproute.MCPRoute, params any) (bool, error) {
	object, err := objectParams(params)
	if err != nil {
		return false, err
	}
	requestID, ok := object["requestId"]
	if !ok || requestID == nil {
		return false, fmt.Errorf("requestId is required")
	}
	reason, err := optionalStringParam(object, "reason")
	if err != nil {
		return false, err
	}
	return h.cancelRequest(route, requestID, reason)
}

func (h *Handler) handleProgressNotification(route *mcproute.MCPRoute, params any) error {
	object, err := objectParams(params)
	if err != nil {
		return err
	}
	token, ok := object["progressToken"]
	if !ok || token == nil {
		return fmt.Errorf("progressToken is required")
	}
	progress, err := numericParam(object, "progress", true)
	if err != nil {
		return err
	}
	total, err := numericParamPointer(object, "total")
	if err != nil {
		return err
	}
	message, err := optionalStringParam(object, "message")
	if err != nil {
		return err
	}
	h.storeProgressNotification(route, token, progress, total, message)
	return nil
}

func (h *Handler) cancelRequest(route *mcproute.MCPRoute, requestID any, reason string) (bool, error) {
	registry := h.mcpRuntimeRegistry()
	if registry == nil || route == nil {
		return false, nil
	}
	return registry.Cancel(resolvedRouteID(route), requestID, reason)
}

func (h *Handler) storeProgressNotification(route *mcproute.MCPRoute, token any, progress float64, total *float64, message string) {
	if registry := h.mcpRuntimeRegistry(); registry != nil && route != nil {
		registry.StoreProgress(resolvedRouteID(route), token, progress, total, message)
	}
}

func (h *Handler) writeRequestError(w http.ResponseWriter, r *http.Request, route *mcproute.MCPRoute, msg mcpRequest, err error) error {
	var boundary *execution.CallError
	if errors.As(err, &boundary) {
		usage.SpanFromContext(r.Context()).SetExtension(usage.MCPExtension{ResultStatus: "error"})
		code := -32000
		status := http.StatusBadGateway
		switch boundary.Category {
		case "invalid_arguments", "unknown_tool":
			code = jsonrpc.CodeInvalidParams
			status = http.StatusBadRequest
		case "unsupported_capability":
			code = jsonrpc.CodeMethodNotFound
			status = http.StatusBadRequest
		case "internal_error":
			code = jsonrpc.CodeInternalError
		}
		return writeMCPError(w, msg.ID, status, code, boundary.Message)
	}
	if errors.Is(err, context.Canceled) {
		usage.SpanFromContext(r.Context()).SetExtension(usage.MCPExtension{
			ResultStatus: "cancelled",
			Cancelled:    usage.Bool(true),
		})
		reason := h.cancelReason(route, msg.ID)
		message := "request cancelled"
		if reason != "" {
			message += ": " + reason
		}
		return writeMCPErrorWithData(w, msg.ID, http.StatusOK, -32000, message, map[string]any{
			"cancelled": true,
			"method":    msg.Method,
		})
	}
	usage.SpanFromContext(r.Context()).SetExtension(usage.MCPExtension{ResultStatus: "error"})
	return writeMCPError(w, msg.ID, http.StatusBadGateway, -32002, err.Error())
}

func (h *Handler) cancelReason(route *mcproute.MCPRoute, requestID any) string {
	if registry := h.mcpRuntimeRegistry(); registry != nil && route != nil {
		return registry.CancelReason(resolvedRouteID(route), requestID)
	}
	return ""
}

func writeMCPResult(w http.ResponseWriter, id any, result any) error {
	return httpjson.Write(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func isNotification(msg mcpRequest) bool {
	return msg.ID == nil && strings.HasPrefix(strings.TrimSpace(msg.Method), "notifications/")
}

func objectParams(src any) (map[string]any, error) {
	if src == nil {
		return map[string]any{}, nil
	}
	params, ok := src.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("params must be an object")
	}
	return params, nil
}

func stringParamFromParams(src any, key string, required bool) (string, error) {
	params, err := objectParams(src)
	if err != nil {
		return "", err
	}
	if required {
		return requiredStringParam(params, key)
	}
	if _, ok := params[key]; !ok {
		return "", nil
	}
	return optionalStringParam(params, key)
}

func requiredStringParam(params map[string]any, key string) (string, error) {
	value, err := optionalStringParam(params, key)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	return value, nil
}

func optionalStringParam(params map[string]any, key string) (string, error) {
	raw, ok := params[key]
	if !ok || raw == nil {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return strings.TrimSpace(value), nil
}

func mapParam(params map[string]any, key string) (map[string]any, error) {
	raw, ok := params[key]
	if !ok {
		return map[string]any{}, nil
	}
	value, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object", key)
	}
	return value, nil
}

func numericParam(params map[string]any, key string, required bool) (float64, error) {
	raw, ok := params[key]
	if !ok || raw == nil {
		if required {
			return 0, fmt.Errorf("%s is required", key)
		}
		return 0, nil
	}
	value, ok := raw.(float64)
	if n, isNumber := raw.(json.Number); isNumber {
		var err error
		value, err = n.Float64()
		ok = err == nil
	}
	if !ok {
		return 0, fmt.Errorf("%s must be a number", key)
	}
	return value, nil
}

func numericParamPointer(params map[string]any, key string) (*float64, error) {
	if _, ok := params[key]; !ok {
		return nil, nil
	}
	value, err := numericParam(params, key, false)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func extractProgressToken(params any) any {
	object, err := objectParams(params)
	if err != nil {
		return nil
	}
	meta, err := mapParam(object, "_meta")
	if err != nil || meta == nil {
		return nil
	}
	token, ok := meta["progressToken"]
	if !ok || token == nil {
		return nil
	}
	return token
}

func resolvedRouteID(route *mcproute.MCPRoute) string {
	if route == nil {
		return ""
	}
	routeID := strings.TrimSpace(route.ID)
	if routeID != "" {
		return routeID
	}
	return "mcp:" + strings.TrimSpace(route.ConnectorID)
}

func decodeCompletionParams(params map[string]any) (sdk.CompleteReference, sdk.CompleteParamsArgument, map[string]string, error) {
	refMap, err := mapParam(params, "ref")
	if err != nil {
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, err
	}
	if refMap == nil {
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, fmt.Errorf("ref is required")
	}
	refType, err := requiredStringParam(refMap, "type")
	if err != nil {
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, fmt.Errorf("ref: %w", err)
	}
	ref := sdk.CompleteReference{Type: refType}
	switch refType {
	case "ref/prompt":
		ref.Name, err = requiredStringParam(refMap, "name")
		if err != nil {
			return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, fmt.Errorf("ref: %w", err)
		}
	case "ref/resource":
		ref.URI, err = requiredStringParam(refMap, "uri")
		if err != nil {
			return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, fmt.Errorf("ref: %w", err)
		}
	default:
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, fmt.Errorf("ref.type %q is not supported", refType)
	}

	argumentMap, err := mapParam(params, "argument")
	if err != nil {
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, err
	}
	if argumentMap == nil {
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, fmt.Errorf("argument is required")
	}
	argumentName, err := requiredStringParam(argumentMap, "name")
	if err != nil {
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, fmt.Errorf("argument: %w", err)
	}
	argumentValue, err := optionalStringParam(argumentMap, "value")
	if err != nil {
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, fmt.Errorf("argument: %w", err)
	}

	arguments, err := completionArguments(params)
	if err != nil {
		return sdk.CompleteReference{}, sdk.CompleteParamsArgument{}, nil, err
	}

	return ref, sdk.CompleteParamsArgument{
		Name:  argumentName,
		Value: argumentValue,
	}, arguments, nil
}

func completionArguments(params map[string]any) (map[string]string, error) {
	read := func(params map[string]any) (map[string]string, error) {
		if _, exists := params["arguments"]; !exists {
			return nil, nil
		}
		fields, err := mapParam(params, "arguments")
		if err != nil {
			return nil, err
		}
		args := make(map[string]string, len(fields))
		for key, raw := range fields {
			value, ok := raw.(string)
			if !ok {
				return nil, fmt.Errorf("arguments.%s must be a string", key)
			}
			args[key] = value
		}
		return args, nil
	}
	legacy, err := read(params)
	if err != nil {
		return nil, err
	}
	ctx, err := mapParam(params, "context")
	if err != nil {
		return nil, err
	}
	args, err := read(ctx)
	if err != nil {
		return nil, fmt.Errorf("context.%w", err)
	}
	if args == nil {
		return legacy, nil
	}
	if legacy != nil && !maps.Equal(args, legacy) {
		return nil, fmt.Errorf("context.arguments conflicts with arguments")
	}
	return args, nil
}

func writeMCPError(w http.ResponseWriter, id any, status int, code int, message string) error {
	return writeMCPErrorWithData(w, id, status, code, message, nil)
}

func writeMCPErrorWithData(w http.ResponseWriter, id any, status int, code int, message string, data any) error {
	return httpjson.Write(w, status, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": message,
			"data":    data,
		},
	})
}

func jsonRPCIDString(id any) string {
	if id == nil {
		return ""
	}
	switch v := id.(type) {
	case string:
		return v
	case float64:
		return fmt.Sprintf("%.0f", v)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(data)
	}
}

func captureMCPToolArgs(ctx context.Context, manager *connectorpkg.Manager, serviceID string) bool {
	if manager == nil || strings.TrimSpace(serviceID) == "" {
		return false
	}
	cfg, err := manager.Get(ctx, serviceID)
	if err != nil {
		return false
	}
	return cfg.Audit.CaptureToolArgs
}
