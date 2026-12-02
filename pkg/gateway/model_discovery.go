package gateway

import (
	"github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
)

func (c *controlPlane) syncModelDiscovery() {
	if c.models == nil {
		return
	}
	var bindings []modelcatalog.ModelBinding
	for _, cfg := range c.routes.PublishedConfigs() {
		if cfg.Kind != routecore.RouteKindLLM || cfg.Disabled {
			continue
		}
		route, err := llmroute.NewLLMRouteFromConfig(cfg)
		if err != nil || route.TargetPolicy == nil {
			continue
		}
		for _, target := range route.TargetPolicy.ModelTargets {
			if target.Kind == "provider-model" {
				bindings = append(bindings, modelcatalog.ModelBinding{ProviderID: target.ProviderID, UpstreamModel: target.UpstreamModel})
			}
		}
	}
	c.models.SetDiscoveryBindings(bindings)
}
