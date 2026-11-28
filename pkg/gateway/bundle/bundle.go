package bundle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/agent-guide/agent-gateway/internal/strictjson"
	"github.com/agent-guide/agent-gateway/pkg/extension"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	connectorpkg "github.com/agent-guide/agent-gateway/pkg/connector"
	agentroute "github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
	llmroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	mcproute "github.com/agent-guide/agent-gateway/pkg/gateway/mcproute"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	virtualkeypkg "github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"gopkg.in/yaml.v3"
)

const (
	APIVersionV1Alpha1 = "gateway.agw/v1alpha1"
	KindGatewayBundle  = "GatewayBundle"
)

var envVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

type GatewayBundle struct {
	LogicalModels  []modelcatalog.LogicalModel    `json:"logicalModels,omitempty"`
	Extensions     []extension.Envelope           `json:"extensions,omitempty"`
	APIVersion     string                         `json:"apiVersion"`
	Kind           string                         `json:"kind"`
	Providers      []provider.ProviderConfig      `json:"providers,omitempty"`
	ProviderModels []modelcatalog.ProviderModel   `json:"providerModels,omitempty"`
	LLMRoutes      []routecore.RouteConfig        `json:"llmRoutes,omitempty"`
	VirtualKeys    []BundleVirtualKey             `json:"virtualKeys,omitempty"`
	Connectors     []connectorpkg.ConnectorConfig `json:"connectors,omitempty"`
	MCPRoutes      []mcproute.MCPRoute            `json:"mcpRoutes,omitempty"`
	AgentRoutes    []agentroute.AgentRouteConfig  `json:"agentRoutes,omitempty"`
	Agents         []agentpkg.Agent               `json:"agents,omitempty"`
	ACPLaunchers   []launcher.Definition          `json:"acpLaunchers,omitempty"`
}

type BundleVirtualKey struct {
	ID              string                              `json:"id,omitempty"`
	Tag             string                              `json:"tag,omitempty"`
	Description     string                              `json:"description,omitempty"`
	Disabled        bool                                `json:"disabled"`
	AllowedRouteIDs []string                            `json:"allowed_route_ids,omitempty"`
	RateLimits      *virtualkeypkg.VirtualKeyRateLimits `json:"rate_limits,omitempty"`
	StatusMessage   string                              `json:"status_message,omitempty"`
	ExpiresAt       time.Time                           `json:"expires_at,omitempty"`
}

type ValidationErrors struct {
	Errors []error
}

func LoadFile(path string) (*GatewayBundle, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read gateway bundle file %q: %w", path, err)
	}
	return DecodeYAML(data)
}

func DecodeYAML(data []byte) (*GatewayBundle, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("decode gateway bundle yaml: %w", err)
	}

	raw, err := yamlJSONValue(&document)
	if err != nil {
		return nil, err
	}
	normalized := normalizeYAMLValue(raw)
	var extensions any
	if root, ok := normalized.(map[string]any); ok {
		extensions = root["extensions"]
		delete(root, "extensions")
	}
	expanded, err := expandEnvValue(normalized)
	if err != nil {
		return nil, err
	}
	if root, ok := expanded.(map[string]any); ok {
		if extensions != nil {
			root["extensions"] = extensions
		}
		if _, exists := root["providerTypes"]; exists {
			return nil, fmt.Errorf("providerTypes is not supported in GatewayBundle; configure provider types at gateway startup")
		}
		if _, exists := root["cliAuthAuthenticators"]; exists {
			return nil, fmt.Errorf("cliAuthAuthenticators is not supported in GatewayBundle; use the external agw-auth tool")
		}
		if _, ok := root["managedModels"]; ok {
			return nil, fmt.Errorf("managedModels was removed; use providerModels for concrete models and logicalModels for shared scheduling")
		}
		legacy := []string{}
		for _, key := range []string{"acpServices", "acpRoutes", "builtinRoutes"} {
			if _, exists := root[key]; exists {
				legacy = append(legacy, key)
			}
		}
		if agents, ok := root["agents"].([]any); ok {
			for _, item := range agents {
				a, _ := item.(map[string]any)
				if _, ok := a["owns_service"]; ok {
					legacy = append(legacy, "Agent.owns_service")
					break
				}
				runtime, _ := a["runtime"].(map[string]any)
				acp, _ := runtime["acp"].(map[string]any)
				if _, ok := acp["service_id"]; ok {
					legacy = append(legacy, "Agent.runtime.acp.service_id")
					break
				}
			}
		}
		if len(legacy) > 0 {
			sort.Strings(legacy)
			return nil, fmt.Errorf("legacy_agent_runtime_config: legacy bundle fields detected (%s); run scripts/migrate-unified-agent-runtime", strings.Join(legacy, ", "))
		}
	}

	jsonBytes, err := json.Marshal(expanded)
	if err != nil {
		return nil, fmt.Errorf("encode gateway bundle intermediate json: %w", err)
	}

	var bundle GatewayBundle
	if err := json.Unmarshal(jsonBytes, &bundle); err != nil {
		return nil, fmt.Errorf("decode gateway bundle: %w", err)
	}
	return &bundle, nil
}

func EncodeYAML(bundle *GatewayBundle) ([]byte, error) {
	if bundle == nil {
		return nil, fmt.Errorf("gateway bundle is required")
	}
	jsonBytes, err := json.Marshal(bundle)
	if err != nil {
		return nil, fmt.Errorf("encode gateway bundle json: %w", err)
	}
	var raw any
	decoder := json.NewDecoder(bytes.NewReader(jsonBytes))
	decoder.UseNumber()
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode gateway bundle json: %w", err)
	}
	removeManagedTimestamps(raw)
	yamlBytes, err := yaml.Marshal(yamlNumbers(raw))
	if err != nil {
		return nil, fmt.Errorf("encode gateway bundle yaml: %w", err)
	}
	return yamlBytes, nil
}

func removeManagedTimestamps(value any) {
	root, ok := value.(map[string]any)
	if !ok {
		return
	}
	for _, family := range []string{
		"providers", "providerModels", "logicalModels", "llmRoutes", "virtualKeys",
		"connectors", "mcpRoutes", "agents", "agentRoutes",
	} {
		items, _ := root[family].([]any)
		for _, item := range items {
			object, _ := item.(map[string]any)
			delete(object, "created_at")
			delete(object, "updated_at")
			delete(object, "read_only")
		}
	}
}

func (b *GatewayBundle) Validate() error {
	return b.validateWithExtensions(false)
}

func (b *GatewayBundle) ValidateForConfigStore() error {
	return b.validateWithExtensions(true)
}

func (b *GatewayBundle) ValidateForStaticConfig() error {
	if b != nil && len(b.Extensions) > 0 {
		return fmt.Errorf("extensions are not supported in static config; use the Admin API or agwctl apply")
	}
	return b.validateStatic()
}
func (b *GatewayBundle) validateStatic() error {
	if len(b.ACPLaunchers) > 0 {
		return fmt.Errorf("acpLaunchers are not supported in static config; use agwctl apply")
	}
	if len(b.Connectors) > 0 {
		return fmt.Errorf("connectors are not supported in static config; use Admin or online Bundle apply")
	}
	if err := b.validate(false); err != nil {
		return err
	}
	for _, family := range []struct {
		name  string
		count int
	}{
		{"agents", len(b.Agents)},
		{"agentRoutes", len(b.AgentRoutes)},
		{"mcpRoutes", len(b.MCPRoutes)},
	} {
		if family.count > 0 {
			return fmt.Errorf("%s are not supported in static config; use agwctl apply", family.name)
		}
	}
	for i := range b.LLMRoutes {
		route, err := llmroutepkg.NewLLMRouteFromConfig(b.LLMRoutes[i])
		if err != nil {
			return fmt.Errorf("llmRoutes[%q]: %w", strings.TrimSpace(b.LLMRoutes[i].ID), err)
		}
		if err := route.ValidateStaticDefinition(); err != nil {
			return fmt.Errorf("llmRoutes[%q]: %w", strings.TrimSpace(b.LLMRoutes[i].ID), err)
		}
	}
	if len(b.VirtualKeys) > 0 {
		return fmt.Errorf("virtualKeys are not supported in static config; create virtual keys through the Admin API after startup")
	}
	return nil
}

func (b *GatewayBundle) validateWithExtensions(configStore bool) error {
	if b != nil && len(b.Extensions) > 0 {
		return fmt.Errorf("extensions require linked registry validation")
	}
	return b.validate(configStore)
}

// ValidateWithRegistry validates resources and extension configuration with explicitly linked schemas.
func (b *GatewayBundle) ValidateWithRegistry(ctx context.Context, r *extension.Registry) error {
	if err := b.ValidateExtensions(ctx, r); err != nil {
		return err
	}
	return b.validate(true)
}
func (b *GatewayBundle) validate(_ bool) error {
	if b == nil {
		return fmt.Errorf("gateway bundle is required")
	}

	errs := &ValidationErrors{}
	if strings.TrimSpace(b.APIVersion) == "" {
		errs.Append(fmt.Errorf("apiVersion is required"))
	} else if b.APIVersion != APIVersionV1Alpha1 {
		errs.Append(fmt.Errorf("apiVersion must be %q", APIVersionV1Alpha1))
	}
	if strings.TrimSpace(b.Kind) == "" {
		errs.Append(fmt.Errorf("kind is required"))
	} else if b.Kind != KindGatewayBundle {
		errs.Append(fmt.Errorf("kind must be %q", KindGatewayBundle))
	}

	launcherIDs := make(map[string]bool, len(b.ACPLaunchers))
	for i := range b.ACPLaunchers {
		def := &b.ACPLaunchers[i]
		def.Normalize()
		if err := def.ValidateCustom(); err != nil {
			errs.Append(fmt.Errorf("acpLaunchers[%d]: %w", i, err))
		}
		if launcherIDs[def.ID] {
			errs.Append(fmt.Errorf("acpLaunchers[%q]: duplicate id", def.ID))
		}
		launcherIDs[def.ID] = true
	}

	providerIDs := map[string]struct{}{}
	routeIDs := map[string]struct{}{}
	for i := range b.Providers {
		b.Providers[i] = provider.NormalizeConfig(b.Providers[i], b.Providers[i].Id, b.Providers[i].ProviderType)
		id := strings.TrimSpace(b.Providers[i].Id)
		if id == "" {
			errs.Append(fmt.Errorf("providers[%d].id is required", i))
			continue
		}
		if _, exists := providerIDs[id]; exists {
			errs.Append(fmt.Errorf("providers[%q]: duplicate id", id))
		} else {
			providerIDs[id] = struct{}{}
		}
		if strings.TrimSpace(b.Providers[i].ProviderType) == "" {
			errs.Append(fmt.Errorf("providers[%q].provider_type is required", id))
			continue
		}
		enabled, ok := provider.IsProviderTypeEnabled(b.Providers[i].ProviderType)
		if !ok {
			errs.Append(fmt.Errorf("providers[%q]: unknown provider_type %q", id, b.Providers[i].ProviderType))
			continue
		}
		if !enabled {
			errs.Append(fmt.Errorf("providers[%q]: provider_type %q is disabled by this gateway runtime", id, b.Providers[i].ProviderType))
		}
	}
	managedKeys := map[[2]string]struct{}{}
	for i := range b.ProviderModels {
		b.ProviderModels[i].Normalize()
		providerID := strings.TrimSpace(b.ProviderModels[i].ProviderID)
		upstreamModel := strings.TrimSpace(b.ProviderModels[i].UpstreamModel)
		if providerID == "" || upstreamModel == "" {
			errs.Append(fmt.Errorf("providerModels[%d]: provider_id and upstream_model are required", i))
			continue
		}
		key := providerID + "/" + upstreamModel
		identity := [2]string{providerID, upstreamModel}
		if _, exists := managedKeys[identity]; exists {
			errs.Append(fmt.Errorf("providerModels[%q]: duplicate provider_id/upstream_model", key))
		} else {
			managedKeys[identity] = struct{}{}
		}
	}
	logicalIDs := map[string]bool{}
	for i := range b.LogicalModels {
		m := &b.LogicalModels[i]
		m.Normalize()
		if err := m.Validate(); err != nil {
			errs.Append(fmt.Errorf("logicalModels[%q]: %w", m.ID, err))
		}
		if logicalIDs[m.ID] {
			errs.Append(fmt.Errorf("logicalModels[%q]: duplicate id", m.ID))
		}
		logicalIDs[m.ID] = true
	}
	pmKeys := map[[2]string]bool{}
	for _, m := range b.ProviderModels {
		pmKeys[[2]string{m.ProviderID, m.UpstreamModel}] = true
		if len(b.Providers) > 0 {
			if _, ok := providerIDs[m.ProviderID]; !ok {
				errs.Append(fmt.Errorf("providerModels: missing provider %q", m.ProviderID))
			}
		}
	}
	for _, m := range b.LogicalModels {
		for _, c := range m.Candidates {
			if len(b.ProviderModels) > 0 && !pmKeys[[2]string{c.ProviderID, c.UpstreamModel}] {
				errs.Append(fmt.Errorf("logicalModels[%q]: missing provider model %q/%q", m.ID, c.ProviderID, c.UpstreamModel))
			}
		}
	}
	for i := range b.LLMRoutes {
		routeID := strings.TrimSpace(b.LLMRoutes[i].ID)
		if routeID == "" {
			errs.Append(fmt.Errorf("llmRoutes[%d].id is required", i))
			continue
		}
		if _, exists := routeIDs[routeID]; exists {
			errs.Append(fmt.Errorf("llmRoutes[%q]: duplicate id", routeID))
		} else {
			routeIDs[routeID] = struct{}{}
		}
		route, err := llmroutepkg.NewLLMRouteFromConfig(b.LLMRoutes[i])
		if err != nil {
			errs.Append(fmt.Errorf("llmRoutes[%q]: %v", routeID, err))
			continue
		}
		if err := route.ValidateDefinition(); err != nil {
			errs.Append(fmt.Errorf("llmRoutes[%q]: %w", routeID, err))
		}
		if p := route.TargetPolicy; p != nil {
			for _, t := range p.ModelTargets {
				if t.Kind == "provider-model" && len(b.ProviderModels) > 0 && !pmKeys[[2]string{t.ProviderID, t.UpstreamModel}] {
					errs.Append(fmt.Errorf("llmRoutes[%q]: missing provider model %q", routeID, t.Name))
				}
				if t.Kind == "logical-model" && len(b.LogicalModels) > 0 && !logicalIDs[t.LogicalModelID] {
					errs.Append(fmt.Errorf("llmRoutes[%q]: missing logical model %q", routeID, t.LogicalModelID))
				}
			}
		}
	}
	virtualKeys := map[string]struct{}{}
	for i := range b.VirtualKeys {
		id := strings.TrimSpace(b.VirtualKeys[i].ID)
		if id == "" {
			errs.Append(fmt.Errorf("virtualKeys[%d].id is required", i))
			continue
		}
		if _, exists := virtualKeys[id]; exists {
			errs.Append(fmt.Errorf("virtualKeys[%q]: duplicate id", id))
		} else {
			virtualKeys[id] = struct{}{}
		}
		if err := b.VirtualKeys[i].ToRuntimeVirtualKey("").ValidateConfiguration(); err != nil {
			errs.Append(fmt.Errorf("virtualKeys[%q]: %w", id, err))
		}
		// allowed_route_ids are validated after every route family has been
		// collected — virtual keys may restrict to routes of any kind.
	}
	connectorIDs := map[string]struct{}{}
	connectorConfigs := map[string]connectorpkg.ConnectorConfig{}
	for i := range b.Connectors {
		b.Connectors[i].Normalize()
		id := b.Connectors[i].ID
		if id == "" {
			errs.Append(fmt.Errorf("connectors[%d].id is required", i))
			continue
		}
		if _, exists := connectorIDs[id]; exists {
			errs.Append(fmt.Errorf("connectors[%q]: duplicate id", id))
		} else {
			connectorIDs[id] = struct{}{}
			connectorConfigs[id] = b.Connectors[i]
		}
		if err := b.Connectors[i].Validate(); err != nil {
			errs.Append(fmt.Errorf("connectors[%q]: %w", id, err))
		}
	}
	mcpRouteIDs := map[string]struct{}{}
	for i := range b.MCPRoutes {
		b.MCPRoutes[i].Normalize()
		id := b.MCPRoutes[i].ID
		if id == "" {
			errs.Append(fmt.Errorf("mcpRoutes[%d].id is required", i))
			continue
		}
		if err := routecore.ValidateRouteID(id); err != nil {
			errs.Append(fmt.Errorf("mcpRoutes[%d]: %w", i, err))
		}
		if _, exists := mcpRouteIDs[id]; exists {
			errs.Append(fmt.Errorf("mcpRoutes[%q]: duplicate id", id))
		} else {
			mcpRouteIDs[id] = struct{}{}
		}
		if b.MCPRoutes[i].Kind != mcproute.RouteKindMCP {
			errs.Append(fmt.Errorf("mcpRoutes[%q]: kind must be %q", id, mcproute.RouteKindMCP))
		}
		if b.MCPRoutes[i].ConnectorID == "" {
			errs.Append(fmt.Errorf("mcpRoutes[%q]: connector_id is required", id))
		}
	}
	agentIngressRouteIDs := map[string]struct{}{}
	agentRouteTargetByID := map[string]string{}
	a2aAgentRouteIDs := map[string]struct{}{}
	for i := range b.AgentRoutes {
		b.AgentRoutes[i].Normalize()
		id := b.AgentRoutes[i].ID
		if id == "" {
			errs.Append(fmt.Errorf("agentRoutes[%d].id is required", i))
			continue
		}
		if err := routecore.ValidateRouteID(id); err != nil {
			errs.Append(fmt.Errorf("agentRoutes[%d]: %w", i, err))
		}
		if _, exists := agentIngressRouteIDs[id]; exists {
			errs.Append(fmt.Errorf("agentRoutes[%q]: duplicate id", id))
		} else {
			agentIngressRouteIDs[id] = struct{}{}
		}
		if b.AgentRoutes[i].Kind != agentroute.RouteKindAgent {
			errs.Append(fmt.Errorf("agentRoutes[%q]: kind must be %q", id, agentroute.RouteKindAgent))
		}
		if b.AgentRoutes[i].Protocol != agentroute.RouteProtocolAT && b.AgentRoutes[i].Protocol != agentroute.RouteProtocolA2A {
			errs.Append(fmt.Errorf("agentRoutes[%q]: protocol must be %q or %q", id, agentroute.RouteProtocolAT, agentroute.RouteProtocolA2A))
		}
		if b.AgentRoutes[i].Protocol == agentroute.RouteProtocolA2A {
			a2aAgentRouteIDs[id] = struct{}{}
			if strings.TrimSpace(b.AgentRoutes[i].MatchPolicy.Host) == "" {
				errs.Append(fmt.Errorf("agentRoutes[%q]: protocol %q requires match_policy.host", id, agentroute.RouteProtocolA2A))
			}
			methods := b.AgentRoutes[i].MatchPolicy.Methods
			if len(methods) > 0 && (!containsFold(methods, "GET") || !containsFold(methods, "POST")) {
				errs.Append(fmt.Errorf("agentRoutes[%q]: protocol %q methods must be empty or contain both GET and POST", id, agentroute.RouteProtocolA2A))
			}
		}
		if b.AgentRoutes[i].AgentID == "" {
			errs.Append(fmt.Errorf("agentRoutes[%q]: agent_id is required", id))
		} else {
			agentRouteTargetByID[id] = b.AgentRoutes[i].AgentID
		}
	}
	// Routes of every kind share one persisted store, so route ids form one
	// global namespace: detect cross-family duplicates and validate virtual-key
	// allowed_route_ids against the union.
	allRouteIDs := map[string]string{}
	for family, ids := range map[string]map[string]struct{}{
		"llmRoutes":   routeIDs,
		"mcpRoutes":   mcpRouteIDs,
		"agentRoutes": agentIngressRouteIDs,
	} {
		for id := range ids {
			if other, exists := allRouteIDs[id]; exists {
				first, second := family, other
				if first > second {
					first, second = second, first
				}
				errs.Append(fmt.Errorf("route id %q is duplicated across %s and %s", id, first, second))
				continue
			}
			allRouteIDs[id] = family
		}
	}
	for i := range b.VirtualKeys {
		id := strings.TrimSpace(b.VirtualKeys[i].ID)
		if id == "" {
			continue
		}
		for _, routeID := range b.VirtualKeys[i].AllowedRouteIDs {
			trimmedRouteID := strings.TrimSpace(routeID)
			if trimmedRouteID == "" {
				errs.Append(fmt.Errorf("virtualKeys[%q]: allowed_route_ids entries must not be empty", id))
				continue
			}
			if len(allRouteIDs) > 0 {
				if _, ok := allRouteIDs[trimmedRouteID]; !ok {
					errs.Append(fmt.Errorf("virtualKeys[%q]: allowed_route_id %q does not exist in bundle routes", id, trimmedRouteID))
				}
			}
		}
	}
	agentIDs := map[string]struct{}{}
	agentsByID := map[string]agentpkg.Agent{}
	agentRouteBindings := map[string]string{}
	for i := range b.Agents {
		b.Agents[i].Normalize()
		id := b.Agents[i].ID
		if id == "" {
			errs.Append(fmt.Errorf("agents[%d].id is required", i))
			continue
		}
		if _, exists := agentIDs[id]; exists {
			errs.Append(fmt.Errorf("agents[%q]: duplicate id", id))
		} else {
			agentIDs[id] = struct{}{}
			agentsByID[id] = b.Agents[i]
		}
		if err := b.Agents[i].Validate(); err != nil {
			errs.Append(fmt.Errorf("agents[%q]: %w", id, err))
			continue
		}
		// Reject dangling references for every referenced object family. Each check
		// is guarded by "the referenced kind is present in the bundle" (mirrors the
		// virtualKeys allowed_route_ids rule): a partial bundle may legitimately
		// reference objects that already live in the config store and are resolved
		// at apply time, so the bundle-local validate only rejects references that
		// it can prove are dangling within the bundle.
		agent := &b.Agents[i]
		checkRefs := func(kind string, refs []string, present map[string]struct{}, store string) {
			if len(present) == 0 {
				return
			}
			for _, ref := range refs {
				if _, ok := present[ref]; !ok {
					errs.Append(fmt.Errorf("agents[%q]: %s %q does not exist in bundle %s", id, kind, ref, store))
				}
			}
		}
		checkRefs("provider_id", agent.Resources.ProviderIDs, providerIDs, "providers")
		checkRefs("connector_id", agent.Resources.ConnectorIDs, connectorIDs, "connectors")
		if agent.Runtime.Builtin != nil {
			for _, sel := range agent.Runtime.Builtin.ToolSelections() {
				if cfg, ok := connectorConfigs[sel.ConnectorID]; ok {
					if err := cfg.ValidateToolSelection(sel.Tools); err != nil {
						errs.Append(fmt.Errorf("agents[%q]: %w", id, err))
					}
				}
			}
		}
		checkRefs("virtual_key_id", agent.Resources.VirtualKeyIDs, virtualKeys, "virtualKeys")
		checkRefs("llm_route_id", agent.Routes.LLMRouteIDs, routeIDs, "llmRoutes")
		checkRefs("mcp_route_id", agent.Routes.MCPRouteIDs, mcpRouteIDs, "mcpRoutes")
		for _, routeID := range agentMCPRouteIDs(*agent) {
			if owner, exists := agentRouteBindings[routeID]; exists {
				errs.Append(fmt.Errorf("agents[%q]: route %q is already bound by agent %q", id, routeID, owner))
			} else {
				agentRouteBindings[routeID] = id
			}
		}

	}
	for routeID, targetID := range agentRouteTargetByID {
		if len(agentIDs) > 0 {
			if _, ok := agentIDs[targetID]; !ok {
				errs.Append(fmt.Errorf("agentRoutes[%q]: agent_id %q does not exist in bundle agents", routeID, targetID))
			}
		}
		if _, isA2A := a2aAgentRouteIDs[routeID]; isA2A {
			if target, ok := agentsByID[targetID]; ok && (target.Runtime.Type != agentpkg.RuntimeTypeHTTP || target.Runtime.HTTP == nil || target.Runtime.HTTP.Protocol != "a2a") {
				errs.Append(fmt.Errorf("agentRoutes[%q]: protocol %q requires an http Agent with runtime.http.protocol=a2a", routeID, agentroute.RouteProtocolA2A))
			}
		}
	}

	// Matching is shared across all route kinds, including disabled entries.
	// Compile the complete bundle view before any apply entry point can publish.
	allRoutes := append([]routecore.RouteConfig(nil), b.LLMRoutes...)
	for _, route := range b.MCPRoutes {
		cfg, err := route.ToConfig()
		if err == nil {
			allRoutes = append(allRoutes, cfg)
		}
	}
	for _, route := range b.AgentRoutes {
		cfg, err := route.ToConfig()
		if err == nil {
			allRoutes = append(allRoutes, cfg)
		}
	}
	if err := routecore.ValidateRouteConfigs(allRoutes); err != nil {
		errs.Append(err)
	}
	if errs.HasErrors() {
		return errs
	}
	return nil
}

func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

func agentMCPRouteIDs(agent agentpkg.Agent) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, routeID := range agent.Routes.MCPRouteIDs {
		if routeID == "" {
			continue
		}
		if _, ok := seen[routeID]; ok {
			continue
		}
		seen[routeID] = struct{}{}
		out = append(out, routeID)
	}
	return out
}

func (key BundleVirtualKey) ToRuntimeVirtualKey(generatedKey string) virtualkeypkg.VirtualKey {
	return virtualkeypkg.VirtualKey{
		ID:              key.ID,
		Key:             generatedKey,
		Tag:             key.Tag,
		Description:     key.Description,
		Disabled:        key.Disabled,
		AllowedRouteIDs: append([]string(nil), key.AllowedRouteIDs...),
		RateLimits:      cloneVirtualKeyRateLimits(key.RateLimits),
		StatusMessage:   key.StatusMessage,
		ExpiresAt:       key.ExpiresAt,
	}
}

func BundleVirtualKeyFromRuntime(key virtualkeypkg.VirtualKey) BundleVirtualKey {
	return BundleVirtualKey{
		ID:              key.ID,
		Tag:             key.Tag,
		Description:     key.Description,
		Disabled:        key.Disabled,
		AllowedRouteIDs: append([]string(nil), key.AllowedRouteIDs...),
		RateLimits:      cloneVirtualKeyRateLimits(key.RateLimits),
		StatusMessage:   key.StatusMessage,
		ExpiresAt:       key.ExpiresAt,
	}
}

func cloneVirtualKeyRateLimits(limits *virtualkeypkg.VirtualKeyRateLimits) *virtualkeypkg.VirtualKeyRateLimits {
	if limits == nil {
		return nil
	}
	cloned := *limits
	if limits.LLM != nil {
		value := *limits.LLM
		cloned.LLM = &value
	}
	if limits.MCP != nil {
		value := *limits.MCP
		cloned.MCP = &value
	}
	if limits.Agent != nil {
		value := *limits.Agent
		cloned.Agent = &value
	}
	return &cloned
}

func (e *ValidationErrors) Append(err error) {
	if e == nil || err == nil {
		return
	}
	e.Errors = append(e.Errors, err)
}

func (e *ValidationErrors) HasErrors() bool {
	return e != nil && len(e.Errors) > 0
}

func (e *ValidationErrors) Error() string {
	if e == nil || len(e.Errors) == 0 {
		return ""
	}
	if len(e.Errors) == 1 {
		return e.Errors[0].Error()
	}
	parts := make([]string, 0, len(e.Errors))
	for _, err := range e.Errors {
		parts = append(parts, err.Error())
	}
	sort.Strings(parts)
	return fmt.Sprintf("gateway bundle validation failed (%d errors): %s", len(parts), strings.Join(parts, "; "))
}

func normalizeYAMLValue(v any) any {
	switch value := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, child := range value {
			out[key] = normalizeYAMLValue(child)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(value))
		for key, child := range value {
			out[fmt.Sprint(key)] = normalizeYAMLValue(child)
		}
		return out
	case []any:
		out := make([]any, 0, len(value))
		for _, child := range value {
			out = append(out, normalizeYAMLValue(child))
		}
		return out
	default:
		return value
	}
}

func expandEnvValue(v any) (any, error) {
	switch value := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, child := range value {
			expanded, err := expandEnvValue(child)
			if err != nil {
				return nil, err
			}
			out[key] = expanded
		}
		return out, nil
	case []any:
		out := make([]any, 0, len(value))
		for _, child := range value {
			expanded, err := expandEnvValue(child)
			if err != nil {
				return nil, err
			}
			out = append(out, expanded)
		}
		return out, nil
	case string:
		return expandEnvString(value)
	default:
		return value, nil
	}
}

func expandEnvString(s string) (string, error) {
	matches := envVarPattern.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return s, nil
	}

	values := map[string]string{}
	for _, match := range matches {
		name := match[1]
		if _, ok := values[name]; ok {
			continue
		}
		value, ok := os.LookupEnv(name)
		if !ok {
			return "", fmt.Errorf("expand env in gateway bundle: environment variable %q is not set", name)
		}
		values[name] = value
	}

	return envVarPattern.ReplaceAllStringFunc(s, func(token string) string {
		match := envVarPattern.FindStringSubmatch(token)
		if len(match) != 2 {
			return token
		}
		return values[match[1]]
	}), nil
}

// ValidateExtensions applies the linked local schema projection without resolving secrets.
func (b *GatewayBundle) ValidateExtensions(ctx context.Context, r *extension.Registry) error {
	if b == nil {
		return fmt.Errorf("gateway bundle is required")
	}
	expanded, err := r.ExpandConfig(b.Extensions)
	if err != nil {
		return err
	}
	out, err := r.Validate(ctx, expanded)
	if err != nil {
		return err
	}
	b.Extensions = out
	return nil
}

// yamlNumber emits the original JSON number as a numeric YAML scalar rather
// than allowing a float64 conversion or quoting json.Number as a string.
type yamlNumber string

func (n yamlNumber) MarshalYAML() (any, error) {
	tag := "!!int"
	if strings.ContainsAny(string(n), ".eE") {
		tag = "!!float"
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: string(n)}, nil
}
func yamlNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		return yamlNumber(x.String())
	case map[string]any:
		for key, child := range x {
			x[key] = yamlNumbers(child)
		}
	case []any:
		for i, child := range x {
			x[i] = yamlNumbers(child)
		}
	}
	return v
}

func (b *GatewayBundle) UnmarshalJSON(data []byte) error {
	type plain GatewayBundle
	var p plain
	if err := strictjson.Decode(data, &p, 64<<20, 256); err != nil {
		return err
	}
	*b = GatewayBundle(p)
	return nil
}
