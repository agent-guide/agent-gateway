package dispatcher

import (
	"errors"
	"net/http"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/internal/statuserr"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/internal/dispatchhttp"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"go.uber.org/zap"
)

const StatusClientClosedRequest = 499

func RequestBodyErrorStatus(err error, fallback int) int {
	return dispatchhttp.RequestBodyErrorStatus(err, fallback)
}

func WriteDispatchError(logger *zap.Logger, protocol, routeID, model string, status int, w http.ResponseWriter, r *http.Request, phase string, clientMessage string, err error, fields ...zap.Field) error {
	logFields := []zap.Field{
		zap.String("protocol", protocol),
		zap.String("route_id", routeID),
		zap.String("model", model),
	}
	return dispatchhttp.WriteError(logger, w, r, status, phase, clientMessage, dispatchErrorType(phase, err), err, append(logFields, fields...)...)
}

func WriteHttpErrorLog(logger *zap.Logger, _ http.ResponseWriter, r *http.Request, status int, phase string, err error, fields ...zap.Field) {
	dispatchhttp.WriteHTTPErrorLog(logger, r, status, phase, err, fields...)
}

func IsClientCanceled(err error) bool {
	return dispatchhttp.IsClientCanceled(err)
}

func WriteProviderErrorLog(logger *zap.Logger, _ http.ResponseWriter, r *http.Request, protocol string, model string, phase string, err error) (int, string) {
	status := statuserr.StatusCode(err, http.StatusBadGateway)
	errmsg := err.Error()
	if IsClientCanceled(err) {
		status = StatusClientClosedRequest
		errmsg = "client canceled request"
	}
	fields := provider.UpstreamErrorFields(err)
	fields = append(fields, zap.String("protocol", protocol))
	fields = append(fields, zap.String("model", model))
	dispatchhttp.WriteHTTPErrorLog(logger, r, status, phase, err, fields...)
	errorType := "provider_request_failed"
	if strings.Contains(strings.ToLower(phase), "stream") {
		errorType = "provider_stream_failed"
	}
	if r != nil {
		usage.SpanFromContext(r.Context()).AddAnnotation("error_type", errorType)
	}
	return status, errmsg
}

func dispatchErrorType(phase string, err error) string {
	var gap *provider.RequirementGap
	var gaps *provider.RequirementGapsError
	if errors.As(err, &gap) || errors.As(err, &gaps) {
		return "protocol_requirement_rejected"
	}
	phase = strings.ToLower(phase)
	switch {
	case strings.Contains(phase, "virtual key"):
		return "virtual_key_rejected"
	case strings.Contains(phase, "prepare"):
		return "protocol_validation_failed"
	case strings.Contains(phase, "provider"):
		return "provider_not_configured"
	case strings.Contains(phase, "route"):
		return "route_not_found"
	case IsClientCanceled(err):
		return "client_cancelled"
	default:
		return "internal_error"
	}
}

func logRequestPhase(logger *zap.Logger, message string, r *http.Request, fields ...zap.Field) {
	dispatchhttp.LogRequestPhase(logger, message, r, fields...)
}
