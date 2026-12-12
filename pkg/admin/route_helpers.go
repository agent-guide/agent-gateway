package admin

import "github.com/agent-guide/agent-gateway/pkg/gateway/routecore"

func filterRouteConfigsByKind(items []routecore.RouteConfig, kind routecore.RouteKind) []routecore.RouteConfig {
	filtered := make([]routecore.RouteConfig, 0, len(items))
	for _, item := range items {
		if item.Kind == kind {
			filtered = append(filtered, item)
		}
	}
	return filtered
}
