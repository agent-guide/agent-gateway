package dispatchhttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/httpjson"
	"github.com/agent-guide/agent-gateway/internal/httplog"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/internal/statuserr"
	"go.uber.org/zap"
)

func RequestBodyErrorStatus(err error, fallback int) int {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return http.StatusRequestEntityTooLarge
	}
	return fallback
}

func WriteError(logger *zap.Logger, w http.ResponseWriter, r *http.Request, status int, phase, clientMessage, errorType string, err error, fields ...zap.Field) error {
	if status <= 0 {
		status = statuserr.StatusCode(err, http.StatusBadGateway)
	}
	WriteHTTPErrorLog(logger, r, status, phase, err, fields...)
	if clientMessage == "" && err != nil {
		clientMessage = err.Error()
	}
	if r != nil {
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", errorType)
	}
	return httpjson.Error(w, status, clientMessage)
}

func WriteHTTPErrorLog(logger *zap.Logger, r *http.Request, status int, phase string, err error, fields ...zap.Field) {
	httplog.Error(logger, "http request failed", r, status,
		fmt.Errorf("%s error: %w", phase, err),
		fields...,
	)
}

func IsClientCanceled(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "context canceled")
}

func requestLogFields(r *http.Request) []zap.Field {
	if r == nil {
		return nil
	}

	headerNames := make([]string, 0, len(r.Header))
	for name := range r.Header {
		headerNames = append(headerNames, strings.ToLower(name))
	}
	slices.Sort(headerNames)

	fields := []zap.Field{
		zap.String("http_method", r.Method),
		zap.String("request_path", r.URL.Path),
		zap.Bool("auth_header_present", strings.TrimSpace(r.Header.Get("Authorization")) != ""),
		zap.Bool("x_api_key_present", strings.TrimSpace(r.Header.Get("x-api-key")) != ""),
		zap.Strings("request_header_names", headerNames),
	}
	if r.URL.RawQuery != "" {
		fields = append(fields, zap.String("request_query", r.URL.RawQuery))
	}
	if sessionID := strings.TrimSpace(r.Header.Get("MCP-Session-Id")); sessionID != "" {
		fields = append(fields, zap.Bool("mcp_session_id_present", true))
	}
	return fields
}

func LogRequestPhase(logger *zap.Logger, message string, r *http.Request, fields ...zap.Field) {
	if logger == nil {
		return
	}
	logFields := requestLogFields(r)
	if r != nil {
		if dims, ok := usage.DimensionsFromContext(r.Context()); ok {
			logFields = append(logFields,
				zap.String("agent_id", dims.AgentID),
				zap.String("runtime_type", dims.RuntimeType),
				zap.String("run_id", dims.RunID),
				zap.String("trace_id", dims.TraceID),
				zap.String("span_id", dims.SpanID),
				zap.String("parent_span_id", dims.ParentSpanID),
			)
		}
	}
	logFields = append(logFields, fields...)
	logger.Debug(message, logFields...)
}
