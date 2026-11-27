package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/agent-guide/agent-gateway/internal/extensionstore"
	runtimebackend "github.com/agent-guide/agent-gateway/pkg/agent/runtimebackend"
	"github.com/agent-guide/agent-gateway/pkg/attribution"
	"github.com/agent-guide/agent-gateway/pkg/connector/egress"
	"github.com/agent-guide/agent-gateway/pkg/distribution"
	"github.com/agent-guide/agent-gateway/pkg/event"
	"github.com/agent-guide/agent-gateway/pkg/extension"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/internal/statuserr"
	acplauncher "github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	builtinpkg "github.com/agent-guide/agent-gateway/pkg/agent/builtin"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	connectorpkg "github.com/agent-guide/agent-gateway/pkg/connector"
	"github.com/agent-guide/agent-gateway/pkg/connector/httpapi"
	"github.com/agent-guide/agent-gateway/pkg/credential"
	credentialscheduler "github.com/agent-guide/agent-gateway/pkg/credential/scheduler"
	agentroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
	llmroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	mcproutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/mcproute"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	virtualkeypkg "github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	einomodelbridge "github.com/agent-guide/agent-gateway/pkg/llm/provider/einomodel"
	mcptracking "github.com/agent-guide/agent-gateway/pkg/mcp/tracking"
	einocomponentmodel "github.com/cloudwego/eino/components/model"
	"go.uber.org/zap"
)

type BootstrapOptions struct {
	HTTPClientObserver   func(context.Context, httpapi.HTTPExecution, time.Time)
	ConnectorEgress      egress.Policy
	EventPublisher       event.Publisher
	ExtensionRegistry    *extension.Registry
	Distribution         distribution.Assembly
	StaticProviderModels []modelcatalog.ProviderModel
	StaticLogicalModels  []modelcatalog.LogicalModel
	StaticLLMRoutes      []routecore.RouteConfig
	StaticMCPRoutes      []routecore.RouteConfig
	StaticAgentRoutes    []routecore.RouteConfig
	StaticProviders      map[string]provider.Provider
	ConfigStoreBackend   configstore.ConfigStoreBackend
	CredentialManager    *credential.Manager
	CredentialScheduler  credentialscheduler.CredentialScheduler
	UsageObserver        usage.InteractionObserver
	UsageQuery           usage.QueryService
	UsageStats           usage.RuntimeStats
	UsagePrometheus      usage.PrometheusProvider
	UsageConfig          usage.Config
	Logger               *zap.Logger
	// ACPRuntime overrides the native ACP turn server the registered ACP
	// backend drives. Nil uses the process-pool runtime manager. Tests inject
	// a fake to exercise Agent-dispatched ACP execution without spawning
	// processes.
	ACPRuntime runtimebackend.ACPTurnServer
	// HTTPBackend overrides the registered HTTP Agent adapter in focused tests.
	// Nil registers the production Path B backend over HTTPRuntimeManager.
	HTTPBackend agentexecution.Backend
}

type AgentGateway struct {
	control *controlPlane
	mu      sync.RWMutex

	extensions          *extension.Manager
	distribution        distribution.Assembly
	configured          bool
	configStoreBackend  configstore.ConfigStoreBackend
	routeConfigManager  *routecore.RouteConfigManager
	llmRouteResolver    *llmroutepkg.LLMRouteResolver
	mcpRouteResolver    *mcproutepkg.MCPRouteResolver
	agentRouteResolver  *agentroutepkg.AgentRouteResolver
	virtualKeyManager   *virtualkeypkg.VirtualKeyManager
	providerManager     *ProviderManager
	credentialManager   *credential.Manager
	credentialScheduler credentialscheduler.CredentialScheduler
	modelCatalog        modelcatalog.Service
	connectorManager    *connectorpkg.Manager
	mcpRuntimeRegistry  *mcptracking.Registry
	agentManager        *agentpkg.Manager
	backends            *runtimebackend.Set
	runtimeRegistry     *agentexecution.Registry
	runRegistry         *agentexecution.RunRegistry
	permissionBroker    *agentexecution.PermissionBroker
	attributionProducer attribution.Producer
	attributionPolicy   attribution.Policy
	eventPublisher      event.Publisher
	usageObserver       usage.InteractionObserver
	usageQuery          usage.QueryService
	usageStats          usage.RuntimeStats
	usagePrometheus     usage.PrometheusProvider
	usageConfig         usage.Config
	logger              *zap.Logger
}

func NewAgentGateway() *AgentGateway {
	return &AgentGateway{
		configured:         false,
		mcpRuntimeRegistry: mcptracking.NewRegistry(),
		runtimeRegistry:    agentexecution.NewRegistry(),
		runRegistry:        agentexecution.NewRunRegistry(),
		permissionBroker:   agentexecution.NewPermissionBroker(),
		usageObserver:      usage.NoopObserver{},
	}
}

func (g *AgentGateway) Bootstrap(ctx context.Context, opts BootstrapOptions) error {
	if err := opts.ConnectorEgress.Validate(); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.control = &controlPlane{backend: opts.ConfigStoreBackend, credentials: opts.CredentialManager}

	var extensionManager *extension.Manager
	if opts.ExtensionRegistry != nil {
		var store extension.Persistence
		if opts.ConfigStoreBackend != nil {
			adapter, err := extensionstore.New(opts.ConfigStoreBackend)
			if err != nil {
				return err
			}
			store = adapter
		}
		manager, err := extension.NewManager(ctx, opts.ExtensionRegistry, store)
		if err != nil {
			return err
		}
		manager.SetPublisher(opts.EventPublisher)
		extensionManager = manager
		defer func() {
			if extensionManager != nil {
				_ = extensionManager.Close(context.Background())
			}
		}()
	}
	g.configureConfigStoreBackend(opts.ConfigStoreBackend)
	staticRoutes := make([]routecore.RouteConfig, 0, len(opts.StaticLLMRoutes)+len(opts.StaticMCPRoutes)+len(opts.StaticAgentRoutes))
	for _, cfg := range opts.StaticLLMRoutes {
		if cfg.Kind == "" {
			cfg.Kind = routecore.RouteKindLLM
		}
		if cfg.Kind != routecore.RouteKindLLM {
			return fmt.Errorf("static LLM route %q has wrong kind", cfg.ID)
		}
		staticRoutes = append(staticRoutes, cfg)
	}
	staticRoutes = append(staticRoutes, opts.StaticMCPRoutes...)
	staticRoutes = append(staticRoutes, opts.StaticAgentRoutes...)
	if err := g.configureRouteResolver(ctx, opts.ConfigStoreBackend, staticRoutes); err != nil {
		return err
	}
	if err := g.configureConnectorManager(ctx, opts); err != nil {
		return err
	}
	launchers, err := loadACPLaunchers(ctx, opts.ConfigStoreBackend)
	if err != nil {
		return fmt.Errorf("load ACP launchers: %w", err)
	}
	if err := g.configureAgentManager(ctx, opts.ConfigStoreBackend, launchers); err != nil {
		return err
	}
	if err := g.configureVirtualKeyManager(ctx, opts.ConfigStoreBackend); err != nil {
		return err
	}
	g.virtualKeyManager.SetPublisher(opts.EventPublisher)
	if err := g.configureProviderResolver(ctx, opts.ConfigStoreBackend, opts.StaticProviders); err != nil {
		return err
	}
	g.credentialManager = opts.CredentialManager
	if g.credentialManager != nil {
		g.credentialManager.SetMutationGuard(g.control.credentialMutation)
	}
	g.credentialScheduler = opts.CredentialScheduler
	if opts.UsageObserver != nil {
		g.usageObserver = opts.UsageObserver
	} else {
		g.usageObserver = usage.NoopObserver{}
	}
	g.attributionPolicy, _ = opts.Distribution.AttributionPolicy()
	g.attributionProducer = opts.Distribution.AttributionProducer
	g.eventPublisher = opts.EventPublisher
	g.usageQuery = opts.UsageQuery
	g.usageStats = opts.UsageStats
	g.usagePrometheus = opts.UsagePrometheus
	g.usageConfig = opts.UsageConfig.Normalized()
	g.logger = opts.Logger
	if err := g.configureModelCatalog(ctx, opts.ConfigStoreBackend, opts.Logger, modelcatalog.StaticModels{ProviderModels: opts.StaticProviderModels, LogicalModels: opts.StaticLogicalModels}); err != nil {
		return err
	}
	// Concrete runtime assembly consumes only explicitly injected capabilities.
	backends, err := runtimebackend.Assemble(ctx, runtimebackend.AssemblyOptions{
		Agents: g.agentManager, Credentials: g.credentialManager,
		Builtin:      builtinpkg.Config{Models: routedChatModelResolver{gateway: g}, Tools: g.connectorManager, Observer: g.usageObserver},
		Registry:     g.runtimeRegistry,
		Controls:     runtimebackend.RuntimeControls{Runs: g.runRegistry, Permissions: g.permissionBroker, Logger: opts.Logger},
		ACPLaunchers: launchers, ACPRuntime: opts.ACPRuntime, HTTPBackend: opts.HTTPBackend,
	})
	if err != nil {
		return err
	}
	g.backends = backends
	if g.agentRouteResolver != nil {
		g.agentRouteResolver.SetA2AProxyLookup(backends.HTTP)
	}
	if extensionManager != nil {
		g.extensions = extensionManager
		g.virtualKeyManager.SetExtensions(extensionManager)

		g.distribution = distribution.Assembly{Edition: opts.Distribution.Edition, Modules: opts.ExtensionRegistry.Manifest().Modules}
		extensionManager = nil
	}
	g.configured = true
	return nil
}

func (g *AgentGateway) Reset() { _ = g.CloseContext(context.Background()) }

// CloseContext retires runtime resources and reports extension teardown failures.
// Native subprocess transports are killed synchronously before this returns.
func (g *AgentGateway) CloseContext(ctx context.Context) (result error) {
	shutdown, cancelShutdown := context.WithTimeout(ctx, extension.LifecycleBudget)
	defer cancelShutdown()
	g.mu.Lock()
	defer g.mu.Unlock()

	// Stop new permission publications and drain every pending continuation
	// before tearing down either native runtime. Claimed builtin decisions live
	// outside the pending broker and are discarded explicitly as well.
	if g.permissionBroker != nil {
		g.permissionBroker.Close(agentexecution.WithPermissionSource(context.Background(), "process_shutdown"))
	}
	if g.runtimeRegistry != nil {
		if backend, err := g.runtimeRegistry.Resolve(agentpkg.RuntimeTypeBuiltin); err == nil {
			if discarder, ok := backend.(interface{ DiscardAllContinuations() }); ok {
				discarder.DiscardAllContinuations()
			}
		}
	}

	if g.virtualKeyManager != nil {
		result = errors.Join(result, g.virtualKeyManager.Close(shutdown))
	}
	if g.extensions != nil {
		result = errors.Join(result, g.extensions.Close(shutdown))
		g.extensions = nil
	}
	g.distribution = distribution.Assembly{}
	g.configured = false
	g.configStoreBackend = nil
	g.routeConfigManager = nil
	g.llmRouteResolver = nil
	g.mcpRouteResolver = nil
	g.agentRouteResolver = nil
	g.virtualKeyManager = nil
	g.providerManager = nil
	g.credentialManager = nil
	g.credentialScheduler = nil
	g.modelCatalog = nil
	if g.connectorManager != nil {
		result = errors.Join(result, g.connectorManager.CloseContext(shutdown))
	}
	g.connectorManager = nil
	g.mcpRuntimeRegistry = mcptracking.NewRegistry()
	result = errors.Join(result, g.backends.CloseContext(shutdown))
	g.backends = nil
	g.agentManager = nil
	g.runtimeRegistry = agentexecution.NewRegistry()
	g.runRegistry = agentexecution.NewRunRegistry()
	g.permissionBroker = agentexecution.NewPermissionBroker()
	g.usageObserver = usage.NoopObserver{}
	g.usageQuery = nil
	g.usageStats = nil
	g.usagePrometheus = nil
	g.usageConfig = usage.Config{}
	g.logger = nil
	return result
}

func (g *AgentGateway) Close() {
	g.Reset()
}

func (g *AgentGateway) ConfigStoreBackend() configstore.ConfigStoreBackend {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.configStoreBackend
}

func (g *AgentGateway) CredentialManager() *credential.Manager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.credentialManager
}

func (g *AgentGateway) CredentialScheduler() credentialscheduler.CredentialScheduler {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.credentialScheduler
}

func (g *AgentGateway) RouteConfigManager() *routecore.RouteConfigManager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.routeConfigManager
}

func (g *AgentGateway) LLMRouteResolver() *llmroutepkg.LLMRouteResolver {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.llmRouteResolver
}

func (g *AgentGateway) MCPRouteResolver() *mcproutepkg.MCPRouteResolver {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.mcpRouteResolver
}

// AgentRouteResolver resolves the unified kind=agent ingress routes. The
// route surface is the only public Agent ingress.
func (g *AgentGateway) AgentRouteResolver() *agentroutepkg.AgentRouteResolver {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.agentRouteResolver
}

// BuiltinHost returns the in-process ADK host serving builtin-runtime agents.
func (g *AgentGateway) BuiltinHost() *builtinpkg.Host {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.backends == nil {
		return nil
	}
	return g.backends.Builtin
}

func (g *AgentGateway) VirtualKeyManager() *virtualkeypkg.VirtualKeyManager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.virtualKeyManager
}

func (g *AgentGateway) ProviderManager() *ProviderManager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.providerManager
}

func (g *AgentGateway) ModelCatalog() modelcatalog.Service {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.modelCatalog
}

func (g *AgentGateway) ConnectorManager() *connectorpkg.Manager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.connectorManager
}

func (g *AgentGateway) MCPRuntimeRegistry() *mcptracking.Registry {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.mcpRuntimeRegistry
}

func (g *AgentGateway) ACPRuntimeManager() *acpsession.Manager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.backends == nil {
		return nil
	}
	return g.backends.ACP
}

func (g *AgentGateway) AgentManager() *agentpkg.Manager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.agentManager
}

func (g *AgentGateway) HTTPRuntimeManager() *runtimebackend.HTTPRuntimeManager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.backends == nil {
		return nil
	}
	return g.backends.HTTP
}

// RuntimeRegistry returns the runtime-neutral Agent backend registry. Runtime
// adapters are registered during Bootstrap and consumed by Agent-bound ACP
// and builtin route turns.
func (g *AgentGateway) RuntimeRegistry() *agentexecution.Registry {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.runtimeRegistry
}

func (g *AgentGateway) RunRegistry() *agentexecution.RunRegistry {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.runRegistry
}

func (g *AgentGateway) PermissionBroker() *agentexecution.PermissionBroker {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.permissionBroker
}

func (g *AgentGateway) UsageObserver() usage.InteractionObserver {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.usageObserver == nil {
		return usage.NoopObserver{}
	}
	return g.usageObserver
}

func (g *AgentGateway) UsageQuery() usage.QueryService {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.usageQuery
}

func (g *AgentGateway) UsageStats() usage.RuntimeStats {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.usageStats
}

func (g *AgentGateway) UsagePrometheus() usage.PrometheusProvider {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.usagePrometheus
}

func (g *AgentGateway) UsageConfig() usage.Config {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.usageConfig.Normalized()
}

func (g *AgentGateway) Match(ctx context.Context, r *http.Request) (routecore.RouteConfig, error) {
	g.mu.RLock()
	manager := g.routeConfigManager
	g.mu.RUnlock()

	if manager == nil {
		return routecore.RouteConfig{}, statuserr.New(http.StatusServiceUnavailable, "llm route config manager is not configured")
	}

	route, ok, err := manager.Match(ctx, r)
	if err != nil {
		return routecore.RouteConfig{}, statuserr.New(http.StatusInternalServerError, fmt.Sprintf("match route: %v", err))
	}
	if !ok {
		return routecore.RouteConfig{}, nil
	}
	return route, nil
}

func (g *AgentGateway) ResolveRoute(ctx context.Context, r *http.Request) (*llmroutepkg.LLMRoute, error) {
	cfg, err := g.Match(ctx, r)
	if err != nil {
		return nil, err
	}
	if cfg.ID == "" || cfg.Kind != routecore.RouteKindLLM {
		return nil, nil
	}

	routeResolver := g.LLMRouteResolver()
	if routeResolver == nil {
		return nil, statuserr.New(http.StatusServiceUnavailable, "llm route resolver is not configured")
	}
	route, err := routeResolver.Resolve(ctx, cfg)
	if err != nil {
		return nil, statuserr.New(http.StatusInternalServerError, fmt.Sprintf("get llm route %q: %v", cfg.ID, err))
	}
	return route, nil
}

func (g *AgentGateway) NewRoutedProvider(route *llmroutepkg.LLMRoute, requestRequirements llmroutepkg.RequestRequirements) (*RoutedProvider, error) {
	resolver := g.providerResolver()
	if resolver == nil {
		return nil, statuserr.New(http.StatusServiceUnavailable, "provider resolver is not configured")
	}
	if route == nil {
		return nil, statuserr.New(http.StatusServiceUnavailable, "llm route is not configured")
	}
	return &RoutedProvider{
		route:               route,
		requestRequirements: requestRequirements,
		providerResolver:    resolver,
		providerConfigs:     g.ProviderManager(),
		modelCatalog:        g.ModelCatalog(),
		credentialMgr:       g.CredentialManager(),
		scheduler:           g.CredentialScheduler(),
		logger:              g.logger,
	}, nil
}

func (g *AgentGateway) ResolveVirtualKey(ctx context.Context, httpReq *http.Request, r routecore.RouteConfig) (*virtualkeypkg.VirtualKey, error) {
	if !r.AuthPolicy.RequireVirtualKey {
		return nil, nil
	}
	candidates := virtualkeypkg.ExtractAPIKeys(httpReq)
	if len(candidates) == 0 {
		return nil, statuserr.New(http.StatusUnauthorized, "virtual key is required")
	}

	g.mu.RLock()
	virtualKeyManager := g.virtualKeyManager
	g.mu.RUnlock()
	if virtualKeyManager == nil {
		return nil, statuserr.New(http.StatusServiceUnavailable, "virtual key manager is not configured")
	}

	// A request may carry candidate keys in both `Authorization` and
	// `x-api-key`; accept the first one that resolves to a usable virtual key
	// for this route, so an unrelated key in one header cannot shadow the valid
	// key in the other.
	var lastErr error = statuserr.New(http.StatusUnauthorized, "invalid virtual key")
	for _, rawKey := range candidates {
		virtualKey, err := virtualKeyManager.GetByKey(ctx, rawKey)
		if err != nil {
			lastErr = statuserr.New(http.StatusUnauthorized, "invalid virtual key")
			continue
		}
		if err := virtualKey.ValidateForRoute(r.ID); err != nil {
			lastErr = err
			continue
		}
		return &virtualKey, nil
	}
	return nil, lastErr
}

func (g *AgentGateway) providerResolver() ProviderResolver {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.providerManager
}

func (g *AgentGateway) configureConfigStoreBackend(configStoreBackend configstore.ConfigStoreBackend) {
	g.configStoreBackend = configStoreBackend
}

func (g *AgentGateway) configureRouteResolver(ctx context.Context, configStoreBackend configstore.ConfigStoreBackend, staticRoutes []routecore.RouteConfig) error {
	_ = ctx
	if g.routeConfigManager != nil || g.llmRouteResolver != nil || g.mcpRouteResolver != nil || g.agentRouteResolver != nil {
		return fmt.Errorf("route config manager and resolvers are already configured")
	}

	var routeStore configstore.ConfigStore
	if configStoreBackend != nil {
		var err error
		routeStore, err = configStoreBackend.Get(schema.StoreRoutes)
		if err != nil {
			return fmt.Errorf("get llm route store: %w", err)
		}
	}
	g.routeConfigManager = routecore.NewRouteConfigManager(routeStore, g.control.routeMutation)
	g.control.routes = g.routeConfigManager
	if err := g.routeConfigManager.InitStaticRoutes(staticRoutes); err != nil {
		return fmt.Errorf("load static route configs: %w", err)
	}
	if err := g.routeConfigManager.Refresh(ctx); err != nil {
		return fmt.Errorf("load route configs: %w", err)
	}
	g.llmRouteResolver = llmroutepkg.NewLLMRouteResolver(g.routeConfigManager)
	g.mcpRouteResolver = mcproutepkg.NewMCPRouteResolver(g.routeConfigManager)
	g.agentRouteResolver = agentroutepkg.NewAgentRouteResolver(g.routeConfigManager)

	return nil
}

func (g *AgentGateway) configureConnectorManager(ctx context.Context, opts BootstrapOptions) error {
	configStoreBackend := opts.ConfigStoreBackend
	if g.connectorManager != nil {
		return nil
	}
	if configStoreBackend == nil {
		return nil
	}
	store, err := configStoreBackend.Get(schema.StoreConnectors)
	if err != nil {
		return err
	}
	policy := opts.ConnectorEgress
	engine, err := httpapi.NewEngine(policy, opts.CredentialManager)
	if err != nil {
		return err
	}
	if store == nil {
		engine.Close()
		return nil
	}
	g.connectorManager = connectorpkg.NewManager(store)
	engine.Observe = opts.HTTPClientObserver
	g.connectorManager.ConfigureHTTP(engine)
	if err := g.connectorManager.ConfigureEgress(policy); err != nil {
		return err
	}
	g.control.connectors = g.connectorManager
	g.connectorManager.Guard = g.control.connectorMutation
	return g.connectorManager.Refresh(ctx)
}

func loadACPLaunchers(ctx context.Context, backend configstore.ConfigStoreBackend) (acplauncher.Launchers, error) {
	launchers := acplauncher.DefaultLaunchers()
	if backend == nil {
		return launchers, nil
	}
	store, err := backend.Get(schema.StoreACPLaunchers)
	if errors.Is(err, configstore.ErrUnknownStoreName) {
		return launchers, nil
	}
	if err != nil {
		return nil, err
	}
	if store == nil {
		return launchers, nil
	}
	records, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(records))
	for _, record := range records {
		definition, ok := record.(acplauncher.Definition)
		if !ok {
			return nil, fmt.Errorf("unexpected launcher record type %T", record)
		}
		if err := definition.ValidateCustom(); err != nil {
			return nil, fmt.Errorf("ACP launcher %q: %w; use scripts/repair-architecture-config", definition.ID, err)
		}
		if seen[definition.ID] {
			return nil, fmt.Errorf("duplicate stored ACP launcher %q", definition.ID)
		}
		seen[definition.ID] = true
		launchers[definition.ID] = definition.Launcher
	}
	return launchers, nil
}

func (g *AgentGateway) configureAgentManager(ctx context.Context, configStoreBackend configstore.ConfigStoreBackend, launchers acplauncher.Launchers) error {
	if g.agentManager != nil {
		return nil
	}
	if configStoreBackend == nil {
		return nil
	}
	store, err := configStoreBackend.Get(schema.StoreAgents)
	if err != nil {
		return err
	}
	manager := agentpkg.NewManager(store, g.control.agentMutation)
	manager.SetRouteLookup(agentRouteLookup{agent: g.agentRouteResolver})
	manager.SetResourceRouteValidator(g.validateAgentResourceRoutes)
	manager.SetRuntimeValidator(func(runtime agentpkg.Runtime) error {
		if runtime.Type != agentpkg.RuntimeTypeACP || runtime.ACP == nil {
			return nil
		}
		_, err := runtime.ACP.HostConfig(launchers)
		return err
	})
	if err := manager.Refresh(ctx); err != nil {
		return fmt.Errorf("load agents: %w", err)
	}
	g.agentManager = manager
	g.control.agents = manager
	if g.agentRouteResolver != nil {
		g.agentRouteResolver.SetAgentLookup(manager)
	}
	return nil
}

// validateAgentResourceRoutes runs on Agent writes, under the same Agent lock
// as guarded LLM and MCP route deletion. It is never called on the request hot path.
func (g *AgentGateway) validateAgentResourceRoutes(ctx context.Context, routes agentpkg.Routes) error {
	for _, group := range []struct {
		ids  []string
		kind routecore.RouteKind
	}{
		{routes.LLMRouteIDs, routecore.RouteKindLLM},
		{routes.MCPRouteIDs, routecore.RouteKindMCP},
	} {
		for _, id := range group.ids {
			cfg, err := g.routeConfigManager.Get(ctx, id)
			if err != nil {
				return fmt.Errorf("validate %s route %q: %w", group.kind, id, err)
			}
			if cfg.Kind != group.kind {
				return fmt.Errorf("route %q has kind %q, want %q", id, cfg.Kind, group.kind)
			}
		}
	}
	return nil
}

// agentRouteLookup adapts the unified AgentRouteConfig resolver to the Agent
// manager's deletion-guard lookup without reversing package dependencies.
type agentRouteLookup struct {
	agent *agentroutepkg.AgentRouteResolver
}

func (l agentRouteLookup) AgentRouteIDsForAgent(ctx context.Context, agentID string) ([]string, error) {
	if l.agent == nil {
		return nil, nil
	}
	configs, err := l.agent.ListConfigs(ctx, agentroutepkg.RouteListOptions{})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, cfg := range configs {
		if cfg.Kind != routecore.RouteKindAgent {
			continue
		}
		target, err := agentroutepkg.DecodeTargetAgentID(cfg.TargetPolicy)
		if err != nil {
			return nil, err
		}
		if target == agentID {
			ids = append(ids, cfg.ID)
		}
	}
	return ids, nil
}

// routedChatModelResolver implements the builtin host's ChatModelResolver:
// every builtin model reference resolves through an LLM route into a
// RoutedProvider wrapped by the einomodel bridge, so credential scheduling,
// candidate fallback, and usage attribution apply unchanged to in-process
// agents.
type routedChatModelResolver struct {
	gateway *AgentGateway
}

func (r routedChatModelResolver) ResolveChatModel(ctx context.Context, llmRouteID, model string, requireTools bool) (einocomponentmodel.ToolCallingChatModel, error) {
	resolver := r.gateway.LLMRouteResolver()
	if resolver == nil {
		return nil, fmt.Errorf("llm route resolver is not configured")
	}
	route, err := resolver.ResolveByID(ctx, llmRouteID)
	if err != nil {
		return nil, err
	}
	if route == nil {
		return nil, fmt.Errorf("llm route %q not found", llmRouteID)
	}
	routed, err := r.gateway.NewRoutedProvider(route, llmroutepkg.RequestRequirements{Model: model, RequireTools: requireTools})
	if err != nil {
		return nil, err
	}
	return einomodelbridge.New(routed, model)
}

func (g *AgentGateway) configureVirtualKeyManager(ctx context.Context, configStoreBackend configstore.ConfigStoreBackend) error {
	_ = ctx
	if g.virtualKeyManager != nil {
		return fmt.Errorf("virtual key manager is not nil")
	}

	var virtualKeyStore configstore.ConfigStore
	if configStoreBackend != nil {
		var err error
		virtualKeyStore, err = configStoreBackend.Get(schema.StoreVirtualKeys)
		if err != nil {
			return fmt.Errorf("get virtual key store: %w", err)
		}
	}

	g.virtualKeyManager = virtualkeypkg.NewVirtualKeyManager(virtualKeyStore)
	return nil
}

func (g *AgentGateway) configureProviderResolver(ctx context.Context, configStoreBackend configstore.ConfigStoreBackend, staticProviders map[string]provider.Provider) error {
	_ = ctx
	if g.providerManager != nil {
		return fmt.Errorf("provider resolver is not nil")
	}

	var providerStore configstore.ConfigStore
	if configStoreBackend != nil {
		var err error
		providerStore, err = configStoreBackend.Get(schema.StoreProviders)
		if err != nil {
			return fmt.Errorf("get provider config store: %w", err)
		}
	}

	providerManager := NewProviderManager(providerStore, g.control.providerMutation)
	if err := providerManager.InitStaticProviders(staticProviders); err != nil {
		return fmt.Errorf("init static providers: %w", err)
	}
	g.providerManager = providerManager
	g.control.providers = providerManager
	return nil
}

func (g *AgentGateway) configureModelCatalog(ctx context.Context, configStoreBackend configstore.ConfigStoreBackend, logger *zap.Logger, static modelcatalog.StaticModels) error {
	_ = ctx
	if g.modelCatalog != nil {
		return fmt.Errorf("model catalog is not nil")
	}

	var modelStore configstore.ConfigStore
	if configStoreBackend != nil {
		var err error
		modelStore, err = configStoreBackend.Get(schema.StoreProviderModels)
		if err != nil {
			return fmt.Errorf("get model store: %w", err)
		}
	}
	g.modelCatalog = modelcatalog.NewService(modelStore, g.providerManager, logger, g.control.modelMutation)
	g.control.models = g.modelCatalog
	g.control.modelStore = modelStore
	var logicalStore configstore.ConfigStore
	if configStoreBackend != nil {
		var err error
		logicalStore, err = configStoreBackend.Get(schema.StoreLogicalModels)
		if err != nil {
			return err
		}
	}
	if err := modelcatalog.ConfigureLogicalModels(g.modelCatalog, logicalStore, g.control.logicalModelMutation, g.control.validateModelGeneration, static); err != nil {
		return fmt.Errorf("load model catalog: %w; inspect with scripts/repair-architecture-config", err)
	}
	if err := g.routeConfigManager.SetReferenceValidator(func(routes []routecore.RouteConfig) error {
		for _, cfg := range routes {
			if err := g.control.validateRouteModelReferences(context.Background(), cfg); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("validate model references: %w; inspect with scripts/repair-architecture-config", err)
	}
	return nil
}

func (g *AgentGateway) Extensions() *extension.Manager {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.extensions
}
func (g *AgentGateway) DistributionManifest() (distribution.Assembly, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.distribution.Clone(), nil
}

// AttributionContext combines explicitly injected trusted identity with runtime
// correlation. Optional producer errors/panics never replace valid core fields.
func (g *AgentGateway) AttributionContext(ctx context.Context, d usage.InteractionDimensions) context.Context {
	g.mu.RLock()
	producer, policy := g.attributionProducer, g.attributionPolicy
	g.mu.RUnlock()
	v := usage.CorrelationFromDimensions(d)
	if producer != nil {
		trusted, err := produceAttribution(ctx, producer)
		trusted.RouteID = ""
		trusted.AgentID = ""
		trusted.RunID = ""
		trusted.VirtualKeyID = ""
		trusted.TraceID = ""
		trusted.SpanID = ""
		trusted.ParentSpanID = ""
		if err == nil && policy.Validate(trusted) == nil {
			v.Subject = trusted.Subject
			v.Tenant = trusted.Tenant
			v.Attributes = trusted.Attributes
		}
	}
	if v.Subject == "" && v.VirtualKeyID != "" && len("virtualkey:"+v.VirtualKeyID) <= 256 {
		v.Subject = "virtualkey:" + v.VirtualKeyID
	}
	next, err := attribution.WithContext(ctx, v, policy)
	if err != nil {
		return ctx
	}
	return next
}
func produceAttribution(ctx context.Context, p attribution.Producer) (v attribution.Value, err error) {
	defer func() {
		if recover() != nil {
			err = &attribution.Error{Field: "producer"}
		}
	}()
	return p(ctx)
}
func (g *AgentGateway) PublishEvent(ctx context.Context, e event.Envelope) bool {
	g.mu.RLock()
	p := g.eventPublisher
	g.mu.RUnlock()
	return p != nil && p.Publish(ctx, e)
}
