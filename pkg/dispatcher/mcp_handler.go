package dispatcher

import (
	"fmt"
	"net/http"

	"github.com/agent-guide/agent-gateway/internal/statuserr"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/internal/dispatchhttp"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/internal/mcp"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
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
	dispatchhttp.LogRequestPhase(h.logger, "dispatcher: mcp route resolved", r,
		zap.String("route_id", route.ID),
		zap.String("service_id", route.ConnectorID),
		zap.String("path_prefix", route.MatchPolicy.PathPrefix),
	)

	return mcp.Serve(w, r, route, serviceManager, h.gateway.MCPRuntimeRegistry(), h.logger)
}
