package dispatcher

import (
	"fmt"
	"net/http"

	"github.com/agent-guide/agent-gateway/pkg/dispatcher/internal/a2a"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/internal/at"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/internal/dispatchhttp"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"go.uber.org/zap"
)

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
	dispatchhttp.LogRequestPhase(h.logger, "dispatcher: agent route resolved", r,
		zap.String("route_id", route.ID),
		zap.String("agent_id", route.AgentID),
		zap.String("path_prefix", route.MatchPolicy.PathPrefix),
	)

	rewritten := RewriteLLMRoutePath(r, route.MatchPolicy.PathPrefix)
	switch route.Protocol {
	case routecore.RouteProtocolA2A:
		return a2a.Serve(w, rewritten, route, h.gateway.AgentManager(), h.gateway.HTTPRuntimeManager())
	case routecore.RouteProtocolAT:
		handled, err := at.Serve(w, rewritten, route, h.gateway.AgentManager(), h.gateway.RuntimeRegistry(), h.logger)
		if handled {
			return err
		}
		return serveNextOrNotFound(next, w, r)
	default:
		return WriteDispatchError(h.logger, string(route.Protocol), route.ID, "", http.StatusServiceUnavailable, w, rewritten, "dispatch agent request", "agent route protocol is not configured", fmt.Errorf("unsupported agent route protocol %q", route.Protocol))
	}
}
