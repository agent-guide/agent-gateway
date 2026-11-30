package dispatcher

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/statuserr"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/internal/dispatchhttp"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"go.uber.org/zap"
)

// DefaultMaxLLMRequestBodyBytes is the ingress limit when the host omits it.
const DefaultMaxLLMRequestBodyBytes = 16 << 20

func (h *Handler) dispatchLLM(w http.ResponseWriter, r *http.Request, next NextHandler, cfg routecore.RouteConfig) error {
	routeResolver := h.gateway.LLMRouteResolver()
	if routeResolver == nil {
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", http.StatusServiceUnavailable, w, r, "resolve llm route", "llm route resolver is not configured", fmt.Errorf("llm route resolver is not configured"))
	}
	route, err := routeResolver.Resolve(r.Context(), cfg)
	if err != nil {
		status := statuserr.StatusCode(err, http.StatusBadGateway)
		return WriteDispatchError(h.logger, string(cfg.Protocol), cfg.ID, "", status, w, r, "resolve llm route", "failed to resolve llm route", err)
	}
	dispatchhttp.LogRequestPhase(h.logger, "dispatcher: llm route resolved", r,
		zap.String("route_id", route.ID),
		zap.String("route_protocol", string(route.Protocol)),
		zap.String("path_prefix", route.MatchPolicy.PathPrefix),
		zap.Bool("uses_models", route.UsesModels()),
	)

	apiName := strings.TrimSpace(string(route.Protocol))
	apiHandler := h.apiHandlers[apiName]
	if apiHandler == nil {
		return WriteDispatchError(h.logger, apiName, route.ID, "", http.StatusServiceUnavailable, w, r, "dispatch llm route", "llm route protocol is not configured", fmt.Errorf("llm route %q protocol %q is not configured", route.ID, apiName))
	}

	rewritten := RewriteLLMRoutePath(r, route.MatchPolicy.PathPrefix)
	if !apiHandler.MatchLLMApi(rewritten) {
		return serveNextOrNotFound(next, w, r)
	}
	if rewritten.ContentLength > h.maxLLMRequestBodyBytes {
		err := &http.MaxBytesError{Limit: h.maxLLMRequestBodyBytes}
		return WriteDispatchError(h.logger, apiHandler.Name(), route.ID, "", http.StatusRequestEntityTooLarge, w, rewritten, "prepare request", fmt.Sprintf("LLM request body exceeds %d bytes", h.maxLLMRequestBodyBytes), err)
	}
	if rewritten.Body != nil {
		rewritten.Body = http.MaxBytesReader(w, rewritten.Body, h.maxLLMRequestBodyBytes)
	}
	dispatchhttp.LogRequestPhase(h.logger, "dispatcher: llm api matched", rewritten,
		zap.String("route_id", route.ID),
		zap.String("llm_api", apiHandler.Name()),
	)

	prepared, requestRequirements, err := apiHandler.PrepareLLMApiRequest(rewritten)
	if err != nil {
		model := ""
		if prepared != nil {
			model = prepared.Model()
		}
		status := statuserr.StatusCode(err, http.StatusBadRequest)
		message := ""
		var bodyErr *http.MaxBytesError
		if errors.As(err, &bodyErr) {
			status = http.StatusRequestEntityTooLarge
			message = fmt.Sprintf("LLM request body exceeds %d bytes", bodyErr.Limit)
		}
		return WriteDispatchError(h.logger, apiHandler.Name(), route.ID, model, status, w, rewritten, "prepare request", message, err)
	}
	if !prepared.IsValid() {
		return WriteDispatchError(h.logger, apiHandler.Name(), route.ID, "", 0, w, rewritten, "prepare request", "", fmt.Errorf("llm api handler returned invalid prepared request"))
	}
	dispatchhttp.LogRequestPhase(h.logger, "dispatcher: llm request prepared", rewritten,
		zap.String("route_id", route.ID),
		zap.String("llm_api", apiHandler.Name()),
		zap.String("request_type", string(prepared.Type)),
		zap.String("requested_model", prepared.Model()),
		zap.Bool("stream", prepared.Stream()),
		zap.Bool("require_streaming", requestRequirements.RequireStreaming),
		zap.String("execution", string(prepared.Disposition)),
		zap.Strings("required_protocol_features", protocolFeatureNames(requestRequirements.ProtocolRequirements)),
	)
	if prepared.Disposition == ExecutionLocal {
		return apiHandler.ServeLLMApi(w, rewritten, nil, prepared)
	}

	// Carry the route-visible default into response encoding as well as routing.
	// Provider execution still rewrites only its attempt-local request copy.
	if prepared.Model() == "" {
		if policy := route.TargetPolicy; policy != nil {
			prepared.SetModel(policy.DefaultModel)
			requestRequirements.Model = prepared.Model()
		}
	}

	routedProvider, err := h.gateway.NewRoutedProvider(route, requestRequirements)
	if err != nil {
		return WriteDispatchError(h.logger, apiHandler.Name(), route.ID, prepared.Model(), 0, w, rewritten, "resolve provider", "", err)
	}
	dispatchhttp.LogRequestPhase(h.logger, "dispatcher: llm provider resolved", rewritten,
		zap.String("route_id", route.ID),
		zap.String("llm_api", apiHandler.Name()),
		zap.String("requested_model", prepared.Model()),
	)

	return apiHandler.ServeLLMApi(w, rewritten, routedProvider, prepared)
}

func protocolFeatureNames(requirements provider.ProtocolRequirementSet) []string {
	features := requirements.Features()
	names := make([]string, len(features))
	for i, feature := range features {
		names[i] = string(feature)
	}
	return names
}
