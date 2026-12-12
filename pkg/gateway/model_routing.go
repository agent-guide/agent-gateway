package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/statuserr"
	"github.com/agent-guide/agent-gateway/pkg/credential"
	credentialscheduler "github.com/agent-guide/agent-gateway/pkg/credential/scheduler"
	"github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider/einomodel"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"go.uber.org/zap"
)

func (g *AgentGateway) NewRoutedProvider(route *llmroute.LLMRoute, requestRequirements llmroute.RequestRequirements) (*RoutedProvider, error) {
	return g.modelRouting().newProvider(route, requestRequirements)
}

func (g *AgentGateway) modelRouting() modelRouting {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.modelRoutingLocked()
}

// modelRouting retains one gateway lifecycle's managers. Each manager
// publishes live snapshots independently. Builtin turns must not reacquire
// g.mu, which CloseContext holds while waiting for the Host to drain.
type modelRouting struct {
	routes      *llmroute.LLMRouteResolver
	providers   *ProviderManager
	catalog     *modelcatalog.Catalog
	credentials *credential.Manager
	scheduler   credentialscheduler.CredentialScheduler
	logger      *zap.Logger
}

func (g *AgentGateway) modelRoutingLocked() modelRouting {
	return modelRouting{
		routes: g.llmRouteResolver, providers: g.providerManager, catalog: g.modelCatalog,
		credentials: g.credentialManager, scheduler: g.credentialScheduler, logger: g.logger,
	}
}

func (r modelRouting) newProvider(route *llmroute.LLMRoute, requirements llmroute.RequestRequirements) (*RoutedProvider, error) {
	if r.providers == nil {
		return nil, statuserr.New(http.StatusServiceUnavailable, "provider resolver is not configured")
	}
	if route == nil {
		return nil, statuserr.New(http.StatusServiceUnavailable, "llm route is not configured")
	}
	p := &RoutedProvider{
		route:               route,
		requestRequirements: requirements,
		providerResolver:    r.providers,
		providerConfigs:     r.providers,
		credentialMgr:       r.credentials,
		scheduler:           r.scheduler,
		logger:              r.logger,
	}
	if r.catalog != nil {
		p.modelCatalog = r.catalog
	}
	return p, nil
}

// RouteVersion fences suspended tool approvals against edits to the
// declared routes, even if the next ADK step would execute a tool first.
func (r modelRouting) RouteVersion(ctx context.Context, ids []string) (string, error) {
	var version strings.Builder
	for _, id := range ids {
		cfg, err := r.routes.GetConfig(ctx, id)
		if err != nil {
			return "", err
		}
		version.WriteString(cfg.Fingerprint())
	}
	return version.String(), nil
}

func (r modelRouting) ResolveChatModel(ctx context.Context, llmRouteID, modelName string, requireTools bool) (model.ToolCallingChatModel, error) {
	if r.routes == nil {
		return nil, fmt.Errorf("llm route resolver is not configured")
	}
	route, err := r.routes.ResolveByID(ctx, llmRouteID)
	if err != nil {
		return nil, err
	}
	if route == nil {
		return nil, fmt.Errorf("llm route %q not found", llmRouteID)
	}
	return einomodel.New(liveChatProvider{r, llmRouteID, requireTools}, modelName)
}

// Cached graphs keep only the route identity. Each attempt sequence uses one
// published snapshot, including fallback, and reflects ADK-bound tools.
type liveChatProvider struct {
	routing      modelRouting
	routeID      string
	requireTools bool
}

func (p liveChatProvider) resolve(ctx context.Context, req *provider.ChatRequest, stream bool) (*RoutedProvider, error) {
	route, err := p.routing.routes.ResolveByID(ctx, p.routeID)
	if err != nil {
		return nil, err
	}
	opts := model.GetCommonOptions(nil, req.Options...)
	requirements := llmroute.RequestRequirements{
		Model: req.Model, RequireTools: p.requireTools || len(opts.Tools) > 0, RequireStreaming: stream,
	}
	if req.ProtocolState != nil {
		requirements.ProtocolRequirements = provider.CloneProtocolRequirementSet(req.ProtocolState.Requirements)
	}
	return p.routing.newProvider(route, requirements)
}

func (p liveChatProvider) Chat(ctx context.Context, req *provider.ChatRequest) (*provider.ChatResponse, error) {
	routed, err := p.resolve(ctx, req, false)
	if err != nil {
		return nil, err
	}
	return routed.Chat(ctx, req)
}

func (p liveChatProvider) StreamChat(ctx context.Context, req *provider.ChatRequest) (*schema.StreamReader[*schema.Message], error) {
	routed, err := p.resolve(ctx, req, true)
	if err != nil {
		return nil, err
	}
	return routed.StreamChat(ctx, req)
}
