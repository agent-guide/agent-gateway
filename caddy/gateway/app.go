package gateway

import (
	"errors"
	"fmt"
	"time"

	configstoresqlite "github.com/agent-guide/agent-gateway/caddy/configstore/sqlite"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/internal/serverassembly"
	"github.com/agent-guide/agent-gateway/internal/strictjson"
	"github.com/agent-guide/agent-gateway/pkg/acp"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	"github.com/agent-guide/agent-gateway/pkg/connector/egress"
	"github.com/agent-guide/agent-gateway/pkg/credential"
	credentialscheduler "github.com/agent-guide/agent-gateway/pkg/credential/scheduler"
	"github.com/agent-guide/agent-gateway/pkg/distribution"
	runtimegateway "github.com/agent-guide/agent-gateway/pkg/gateway"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"go.uber.org/zap"
)

func init() {
	caddy.RegisterModule(App{})
}

// App is the Caddy app module for the Agent Gateway.
// It owns the shared gateway services and their configuration lifecycle.
type App struct {
	ProviderModels []modelcatalog.ProviderModel `json:"provider_models,omitempty"`
	LogicalModels  []modelcatalog.LogicalModel  `json:"logical_models,omitempty"`
	// Providers lists the configured LLM providers.
	Providers map[string]provider.ProviderConfig `json:"providers,omitempty"`
	// ConfigStore configures persistent admin/auth state storage.
	ConfigStoreRaw caddy.ModuleMap `json:"config_store,omitempty" caddy:"namespace=agent_gateway.config_store_backends"`
	// ProviderTypes configures startup-only provider type availability.
	ProviderTypes []provider.ProviderTypeSetting `json:"provider_types,omitempty"`
	// CredentialRefreshCommand is the external executable used for
	// request-time credential refresh. It defaults to agw-auth.
	CredentialRefreshCommand string `json:"credential_refresh_command,omitempty"`
	// CredentialRefreshArgs are static arguments passed to the external
	// credential refresh executable. They default to ["refresh"] when the
	// command is omitted.
	CredentialRefreshArgs []string `json:"credential_refresh_args,omitempty"`
	// LLMRoutes lists statically configured gateway LLM route configs from the Caddyfile app block.
	LLMRoutes []routecore.RouteConfig `json:"llm_routes,omitempty"`
	// ACP configures the shared process pool for all ACP Agents.
	ACP acp.PoolConfig `json:"acp,omitzero"`
	// ConnectorEgress controls outbound HTTP API and MCP HTTP/SSE destinations.
	ConnectorEgress egress.Policy `json:"connector_egress,omitzero"`
	// Metrics configures observability retention, agent-chain governance and OTLP.
	Metrics distribution.MetricsConfig `json:"metrics,omitzero"`

	logger          *zap.Logger
	credentialMgr   *credential.Manager
	credentialSched credentialscheduler.CredentialScheduler
	configBackend   configstore.ConfigStoreBackend
	providers       map[string]provider.Provider
	agentGateway    *runtimegateway.AgentGateway
	usageService    *usage.UsageService
	lifecycle       *serverassembly.Lifecycle
}

// CaddyModule returns the Caddy module information.
func (App) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "agent_gateway",
		New: func() caddy.Module { return new(App) },
	}
}

// Provision sets up the app.
func (a *App) Provision(ctx caddy.Context) (provisionErr error) {
	if err := a.ACP.Validate(); err != nil {
		return err
	}
	if err := a.ConnectorEgress.Validate(); err != nil {
		return err
	}
	defer func() {
		if provisionErr != nil {
			provisionErr = errors.Join(provisionErr, a.lifecycle.Close())
		}
	}()
	a.logger = ctx.Logger(a)
	a.agentGateway = runtimegateway.NewAgentGateway()
	a.lifecycle = &serverassembly.Lifecycle{Runtime: a.agentGateway.CloseContext}

	if err := a.provisionConfigStore(ctx); err != nil {
		return fmt.Errorf("init config store: %w", err)
	}
	a.provisionUsageService()
	a.lifecycle.Usage = a.usageService
	assembly := serverassembly.CurrentCaddyAssembly()
	policy, err := assembly.AttributionPolicy()
	if err != nil {
		return err
	}
	if err := a.usageService.ConfigurePublic(policy, assembly.EventSinks); err != nil {
		return err
	}
	// Provider type availability is startup-only. Always reconfigure so a
	// reload that omits provider_types resets to "all enabled" instead of
	// inheriting the previous process state.
	if len(a.ProviderTypes) > 0 {
		if err := provider.ConfigureProviderTypes(a.ProviderTypes, true); err != nil {
			return fmt.Errorf("configure provider types: %w", err)
		}
	} else {
		provider.EnableAllProviderTypes()
	}
	credentials, err := serverassembly.NewCredentials(a.configBackend, a.CredentialRefreshCommand, a.CredentialRefreshArgs)
	if err != nil {
		return err
	}
	a.credentialMgr, a.credentialSched = credentials.Manager, credentials.Scheduler

	if err := a.provisionProviders(ctx); err != nil {
		return fmt.Errorf("provision providers: %w", err)
	}
	if err := a.credentialMgr.Load(ctx); err != nil {
		return fmt.Errorf("load credentials: %w", err)
	}
	registry, err := assembly.Registry()
	if err != nil {
		return err
	}
	if err := a.agentGateway.Bootstrap(ctx, runtimegateway.BootstrapOptions{
		ExtensionRegistry: registry, Distribution: assembly, EventPublisher: a.usageService,
		HTTPClientObserver:   a.usageService.HTTPClientObserver,
		ACP:                  a.ACP,
		ConnectorEgress:      a.ConnectorEgress,
		StaticLLMRoutes:      a.LLMRoutes,
		StaticProviderModels: a.ProviderModels,
		StaticLogicalModels:  a.LogicalModels,
		StaticProviders:      a.providers,
		ConfigStoreBackend:   a.configBackend,
		CredentialManager:    a.credentialMgr,
		CredentialScheduler:  a.credentialSched,
		UsageObserver:        a.usageService.Observer(),
		UsageQuery:           a.usageService.Query(),
		UsageStats:           a.usageService,
		UsagePrometheus:      a.usageService.Prometheus(),
		UsageConfig:          serverassembly.UsageConfig(a.Metrics).Normalized(),
		Logger:               a.logger,
	}); err != nil {
		return fmt.Errorf("configure agent gateway: %w", err)
	}
	// Inject the agent attributor now that the agent manager exists, so the usage
	// observer can stamp agent_id at write time.
	if attribution := a.usageService.Attribution(); attribution != nil {
		if manager := a.agentGateway.AgentManager(); manager != nil {
			attribution.Set(manager)
		}
	}

	a.logger.Info("Agent Gateway provisioned")
	return nil
}

// CredentialManager returns the shared upstream credential manager.
func (a *App) CredentialManager() *credential.Manager {
	return a.credentialMgr
}

// AgentGateway returns the gateway instance owned by this app.
// It returns nil if called before Provision completes.
func (a *App) AgentGateway() *runtimegateway.AgentGateway {
	return a.agentGateway
}

func (a *App) ConfigStore() configstore.ConfigStoreBackend {
	return a.configBackend
}

// Provider returns a configured provider by name.
func (a *App) Provider(name string) (provider.Provider, bool) {
	if a.providers == nil {
		return nil, false
	}
	prov, ok := a.providers[name]
	return prov, ok
}

// Validate validates the app configuration.
func (a *App) Validate() error {
	return a.ACP.Validate()
}

// Start starts the app.
func (a *App) Start() error {
	if a.usageService != nil {
		a.usageService.Start()
	}
	a.logger.Info("Agent Gateway started")
	return nil
}

// Stop stops the app.
func (a *App) Stop() error { return a.lifecycle.Close() }

func (a *App) provisionUsageService() {
	a.usageService = serverassembly.NewUsage(a.configBackend, a.logger, serverassembly.UsageConfig(a.Metrics))
}

// GetApp retrieves the agent gateway app from the Caddy context.
func GetApp(ctx caddy.Context) (*App, error) {
	appIface, err := ctx.App("agent_gateway")
	if err != nil {
		return nil, err
	}
	app, ok := appIface.(*App)
	if !ok {
		return nil, fmt.Errorf("agent_gateway app is not *gateway.App")
	}
	return app, nil
}

func (a *App) provisionConfigStore(ctx caddy.Context) error {
	if len(a.ConfigStoreRaw) == 0 {
		a.ConfigStoreRaw = caddy.ModuleMap{
			"sqlite": caddyconfig.JSON(&configstoresqlite.SQLiteConfigStoreBackend{}, nil),
		}
	}

	modules, err := ctx.LoadModule(a, "ConfigStoreRaw")
	if err != nil {
		return err
	}

	loaded, ok := modules.(map[string]any)
	if !ok {
		return fmt.Errorf("unexpected config store backend module type %T", modules)
	}
	if len(loaded) != 1 {
		return fmt.Errorf("expected exactly one config store backend module, got %d", len(loaded))
	}

	for name, mod := range loaded {
		backend, ok := mod.(configstore.ConfigStoreBackend)
		if !ok {
			return fmt.Errorf("config store backend module %q does not implement configstore.ConfigStoreBackend", name)
		}
		a.configBackend = backend
		a.lifecycle.Store, _ = backend.(interface{ Close() error })
		if err := schema.RegisterDefaultStores(backend); err != nil {
			return err
		}
		return nil
	}

	return fmt.Errorf("no config store backend module loaded")
}

func (a *App) provisionProviders(_ caddy.Context) error {
	if len(a.Providers) == 0 {
		a.providers = map[string]provider.Provider{}
		return nil
	}

	a.providers = make(map[string]provider.Provider, len(a.Providers))
	for name, cfg := range a.Providers {
		cfg = provider.NormalizeConfig(cfg, name, cfg.ProviderType)
		if cfg.Id != name {
			return fmt.Errorf("provider %q config id %q must match registration id", name, cfg.Id)
		}
		prov, err := provider.NewProvider(cfg)
		if err != nil {
			return fmt.Errorf("init provider %q: %w", name, err)
		}
		a.providers[name] = prov
	}
	return nil
}

// Interface guards
var (
	_ caddy.App          = (*App)(nil)
	_ caddy.Provisioner  = (*App)(nil)
	_ caddy.Validator    = (*App)(nil)
	_ caddy.CleanerUpper = (*App)(nil)
)

// Cleanup also handles Caddy validation and failed provisioning.
func (a *App) Cleanup() error {
	return a.Stop()
}

func (a *App) UnmarshalJSON(data []byte) error {
	type plain App
	// Accept Caddy duration strings as well as integer nanoseconds.
	var p struct {
		plain
		ACP struct {
			acp.PoolConfig
			DefaultIdleTTL caddy.Duration `json:"default_idle_ttl"`
		} `json:"acp"`
	}
	if err := strictjson.DecodeEnvelope(data, &p, 64<<20, 256, "acp"); err != nil {
		return err
	}
	p.plain.ACP = p.ACP.PoolConfig
	p.plain.ACP.DefaultIdleTTL = time.Duration(p.ACP.DefaultIdleTTL)
	if err := p.plain.ACP.Validate(); err != nil {
		return err
	}
	*a = App(p.plain)
	return nil
}
