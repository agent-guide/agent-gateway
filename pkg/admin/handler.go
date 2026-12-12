package admin

import (
	"bytes"
	"fmt"
	"github.com/agent-guide/agent-gateway/pkg/extension"
	"io"
	"net/http"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/httpcapture"
	"github.com/agent-guide/agent-gateway/internal/httplog"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/internal/strictjson"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	builtinpkg "github.com/agent-guide/agent-gateway/pkg/agent/builtin"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	connectorpkg "github.com/agent-guide/agent-gateway/pkg/connector"
	"github.com/agent-guide/agent-gateway/pkg/credential"
	"github.com/agent-guide/agent-gateway/pkg/gateway"
	"github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
	llmroute "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	mcproute "github.com/agent-guide/agent-gateway/pkg/gateway/mcproute"
	mcptracking "github.com/agent-guide/agent-gateway/pkg/gateway/mcproute/tracking"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	virtualkeypkg "github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
	"go.uber.org/zap"
)

// MaxRequestBodyBytes is the shared received-byte limit for every Admin route.
const MaxRequestBodyBytes = 4 * 1024 * 1024

// A missing grant list or decision list carries policy meaning. Reject null
// and ambiguous fields before applying defaults to these closed schemas.
func decodeAdminObject[T any](r *http.Request, name string) (T, error) {
	defer r.Body.Close()
	var zero T
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return zero, err
	}
	var value *T
	if err := strictjson.DecodeStruct(body, &value, MaxRequestBodyBytes, 64); err != nil {
		return zero, err
	}
	if value == nil {
		return zero, fmt.Errorf("%s must be an object", name)
	}
	return *value, nil
}

// Handler handles Admin API requests under /admin/.
type Handler struct {
	gateway                  *gateway.AgentGateway
	extensions               *extension.Manager
	credentialManager        *credential.Manager
	configStoreBackend       configstore.ConfigStoreBackend
	routeConfigManager       *routecore.RouteConfigManager
	sharedLLMRouteResolver   *llmroute.LLMRouteResolver
	sharedMCPRouteResolver   *mcproute.MCPRouteResolver
	sharedAgentRouteResolver *agentroute.AgentRouteResolver
	sharedConnectorManager   *connectorpkg.Manager
	agentManager             *agentpkg.Manager
	builtinHost              *builtinpkg.Host
	virtualKeyManager        *virtualkeypkg.VirtualKeyManager
	providerManager          *gateway.ProviderManager
	modelCatalog             *modelcatalog.Catalog
	mcpRuntimeRegistry       *mcptracking.Registry
	acpRuntimeManager        *acpsession.Manager
	runtimeRegistry          *agentexecution.Registry
	runRegistry              *agentexecution.RunRegistry
	permissionBroker         *agentexecution.PermissionBroker
	usageObserver            usage.InteractionObserver
	usageQuery               usage.QueryService
	usageStats               usage.RuntimeStats
	usagePrometheus          usage.PrometheusProvider
	mux                      *http.ServeMux
	agentRoutesMux           *http.ServeMux
	logger                   *zap.Logger
}

// NewHandler constructs an admin Handler.
// logger may be nil (a no-op logger is used in that case).
func NewHandler(agentGateway *gateway.AgentGateway, logger *zap.Logger) *Handler {
	if logger == nil {
		logger = zap.NewNop()
	}

	var credentialMgr *credential.Manager
	var configStoreBackend configstore.ConfigStoreBackend
	var routeConfigManager *routecore.RouteConfigManager
	var sharedLLMRouteResolver *llmroute.LLMRouteResolver
	var sharedMCPRouteResolver *mcproute.MCPRouteResolver
	var sharedAgentRouteResolver *agentroute.AgentRouteResolver
	var sharedConnectorManager *connectorpkg.Manager
	var agentManager *agentpkg.Manager
	var builtinHost *builtinpkg.Host
	var virtualKeyManager *virtualkeypkg.VirtualKeyManager
	var providerManager *gateway.ProviderManager
	var modelCatalog *modelcatalog.Catalog
	var mcpRuntimeRegistry *mcptracking.Registry
	var acpRuntimeManager *acpsession.Manager
	var runtimeRegistry *agentexecution.Registry
	var runRegistry *agentexecution.RunRegistry
	var permissionBroker *agentexecution.PermissionBroker
	var usageObserver usage.InteractionObserver
	var usageQuery usage.QueryService
	var usageStats usage.RuntimeStats
	var usagePrometheus usage.PrometheusProvider
	if agentGateway != nil {
		credentialMgr = agentGateway.CredentialManager()
		configStoreBackend = agentGateway.ConfigStoreBackend()
		routeConfigManager = agentGateway.RouteConfigManager()
		sharedLLMRouteResolver = agentGateway.LLMRouteResolver()
		sharedMCPRouteResolver = agentGateway.MCPRouteResolver()
		sharedAgentRouteResolver = agentGateway.AgentRouteResolver()
		sharedConnectorManager = agentGateway.ConnectorManager()
		agentManager = agentGateway.AgentManager()
		builtinHost = agentGateway.BuiltinHost()
		virtualKeyManager = agentGateway.VirtualKeyManager()
		providerManager = agentGateway.ProviderManager()
		modelCatalog = agentGateway.ModelCatalog()
		mcpRuntimeRegistry = agentGateway.MCPRuntimeRegistry()
		acpRuntimeManager = agentGateway.ACPRuntimeManager()
		runtimeRegistry = agentGateway.RuntimeRegistry()
		runRegistry = agentGateway.RunRegistry()
		permissionBroker = agentGateway.PermissionBroker()
		usageObserver = agentGateway.UsageObserver()
		usageQuery = agentGateway.UsageQuery()
		usageStats = agentGateway.UsageStats()
		usagePrometheus = agentGateway.UsagePrometheus()
	}

	h := &Handler{
		gateway:                  agentGateway,
		credentialManager:        credentialMgr,
		configStoreBackend:       configStoreBackend,
		routeConfigManager:       routeConfigManager,
		sharedLLMRouteResolver:   sharedLLMRouteResolver,
		sharedMCPRouteResolver:   sharedMCPRouteResolver,
		sharedAgentRouteResolver: sharedAgentRouteResolver,
		sharedConnectorManager:   sharedConnectorManager,
		agentManager:             agentManager,
		builtinHost:              builtinHost,
		virtualKeyManager:        virtualKeyManager,
		providerManager:          providerManager,
		modelCatalog:             modelCatalog,
		mcpRuntimeRegistry:       mcpRuntimeRegistry,
		acpRuntimeManager:        acpRuntimeManager,
		runtimeRegistry:          runtimeRegistry,
		runRegistry:              runRegistry,
		permissionBroker:         permissionBroker,
		usageObserver:            usageObserver,
		usageQuery:               usageQuery,
		usageStats:               usageStats,
		usagePrometheus:          usagePrometheus,
		logger:                   logger,
	}
	if agentGateway != nil {
		h.extensions = agentGateway.Extensions()
	}
	h.mux = http.NewServeMux()
	h.agentRoutesMux = http.NewServeMux()
	// Keep AgentRouteConfig patterns separate: Go's ServeMux considers
	// /admin/agents/routes/{id} and /admin/agents/{id}/workspace conflicting
	// wildcard patterns and panics if both are registered on one mux.
	// The Admin API does not authenticate requests itself; protect the mount
	// with the HTTP deployment boundary (Caddy basic_auth, mTLS, a reverse
	// proxy authenticator, or the standalone daemon's Basic Auth wrapper).
	for _, route := range h.Routes() {
		if strings.HasPrefix(route.Path, "/admin/agents/routes") {
			h.agentRoutesMux.HandleFunc(route.Method+" "+route.Path, route.Handler)
		} else {
			h.mux.HandleFunc(route.Method+" "+route.Path, route.Handler)
		}
	}
	if h.extensions != nil {
		for _, route := range h.extensions.AdminRoutes() {
			h.mux.HandleFunc(route.Method+" "+route.Path, h.contributedHandler(route))
		}
	}
	return h
}

// ServeHTTP dispatches admin API requests, including CORS preflight handling.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rr := httpcapture.NewResponseRecorder(w)
	defer func() {
		if recovered := recover(); recovered != nil {
			httplog.Error(h.logger, "admin request panicked", r, http.StatusInternalServerError, nil, zap.Any("panic", recovered))
			extensionJSON(rr, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		}
		httplog.ResponseError(h.logger, "admin request failed", r, rr)
	}()

	if origin := r.Header.Get("Origin"); origin != "" {
		rr.Header().Set("Access-Control-Allow-Origin", origin)
		rr.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		rr.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		rr.Header().Set("Access-Control-Max-Age", "86400")
	}

	// Read the entire bounded body before dispatch. A decoder may otherwise
	// commit a valid leading object before noticing oversized trailing bytes.
	encoding := strings.TrimSpace(strings.Join(r.Header.Values("Content-Encoding"), ","))
	if encoding != "" && !strings.EqualFold(encoding, "identity") {
		extensionJSON(rr, http.StatusUnsupportedMediaType, map[string]string{"error": "compressed request bodies are unsupported"})
		return
	}
	if r.Body != nil {
		body := r.Body
		defer body.Close()
		raw, err := io.ReadAll(io.LimitReader(body, MaxRequestBodyBytes+1))
		if len(raw) > MaxRequestBodyBytes {
			extensionJSON(rr, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body exceeds 4194304 bytes"})
			return
		}
		if err != nil {
			extensionJSON(rr, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
	}
	if r.Method == "OPTIONS" {
		rr.WriteHeader(http.StatusNoContent)
		return
	}
	if h.gateway != nil {
		r = r.WithContext(h.gateway.AttributionContext(r.Context(), usage.InteractionDimensions{}))
	}
	if r.URL.Path == "/admin/agents/routes" || strings.HasPrefix(r.URL.Path, "/admin/agents/routes/") {
		h.agentRoutesMux.ServeHTTP(rr, r)
		return
	}
	h.mux.ServeHTTP(rr, r)
}

func (h *Handler) connectorManager() (*connectorpkg.Manager, error) {
	if h.sharedConnectorManager == nil {
		return nil, fmt.Errorf("mcp service manager is not configured")
	}
	return h.sharedConnectorManager, nil
}

func (h *Handler) mcpRouteResolver() (*mcproute.MCPRouteResolver, error) {
	if h.sharedMCPRouteResolver != nil {
		return h.sharedMCPRouteResolver, nil
	}
	manager := h.routeConfigManager
	if manager == nil {
		return nil, configstore.ErrUnknownStoreName
	}
	return mcproute.NewMCPRouteResolver(manager), nil
}

func (h *Handler) agentRouteResolver() (*agentroute.AgentRouteResolver, error) {
	if h.sharedAgentRouteResolver != nil {
		return h.sharedAgentRouteResolver, nil
	}
	manager := h.routeConfigManager
	if manager == nil {
		return nil, configstore.ErrUnknownStoreName
	}
	resolver := agentroute.NewAgentRouteResolver(manager)
	resolver.SetAgentLookup(h.agentManager)
	return resolver, nil
}
