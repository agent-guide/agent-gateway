package ctlcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/extension"

	"github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	adminclient "github.com/agent-guide/agent-gateway/pkg/admin/client"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	connectorpkg "github.com/agent-guide/agent-gateway/pkg/connector"
	agentroute "github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
	bundlepkg "github.com/agent-guide/agent-gateway/pkg/gateway/bundle"
	llmroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	mcproute "github.com/agent-guide/agent-gateway/pkg/gateway/mcproute"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	virtualkeypkg "github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

type gatewayApplySummary struct {
	File    string                    `json:"file"`
	Status  string                    `json:"status"`
	Actions []gatewayApplyAction      `json:"actions"`
	Counts  gatewayApplySummaryCounts `json:"counts"`
}

type gatewayApplyAction struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Action string `json:"action"`
	Error  string `json:"error,omitempty"`
}

type gatewayApplySummaryCounts struct {
	Create int `json:"create"`
	Update int `json:"update"`
	Skip   int `json:"skip"`
	Error  int `json:"error"`
}

func (s *commandState) runGatewayApply(ctx context.Context, path string) error {
	if path == "" {
		return fmt.Errorf("--file is required")
	}
	bundle, err := bundlepkg.LoadFile(path)
	if err != nil {
		return err
	}
	if err := bundle.ValidateWithRegistry(ctx, s.extensionRegistry); err != nil {
		return err
	}

	client := s.newGatewayClient()
	if err := checkACPLauncherReferences(ctx, client, bundle); err != nil {
		return err
	}
	summary := gatewayApplySummary{
		File:   path,
		Status: "ok",
	}

	applyErrs := []error{}
	record := func(kind, id, action string, err error) {
		item := gatewayApplyAction{Kind: kind, ID: id, Action: action}
		switch action {
		case "create":
			summary.Counts.Create++
		case "update":
			summary.Counts.Update++
		case "skip":
			summary.Counts.Skip++
		case "error":
			summary.Counts.Error++
		}
		if err != nil {
			item.Error = err.Error()
			applyErrs = append(applyErrs, err)
			summary.Status = "error"
		}
		summary.Actions = append(summary.Actions, item)
	}

	if err := applyExtensions(ctx, client, bundle, record); err != nil {
		if s.outputFormat == "json" {
			if printErr := s.printJSON(summary); printErr != nil {
				return printErr
			}
		} else {
			s.printGatewayApplySummary(summary)
		}
		return err
	}
	if err := applyProviders(ctx, client, bundle, record); err != nil {
		return err
	}
	if err := applyProviderModels(ctx, client, bundle, record); err != nil {
		return err
	}
	if err := applyLogicalModels(ctx, client, bundle, record); err != nil {
		return err
	}
	if err := applyLLMRoutes(ctx, client, bundle, record); err != nil {
		return err
	}
	if err := applyConnectors(ctx, client, bundle, record); err != nil {
		return err
	}
	if err := applyMCPRoutes(ctx, client, bundle, record); err != nil {
		return err
	}
	failedLaunchers := make(map[string]bool)
	for _, def := range bundle.ACPLaunchers {
		action, err := client.SetACPLauncher(ctx, def)
		if err != nil {
			failedLaunchers[def.ID] = true
			record("acp_launcher", def.ID, "error", fmt.Errorf("ACP launcher %q: %w", def.ID, err))
			continue
		}
		record("acp_launcher", def.ID, action, nil)
	}
	if err := applyAgents(ctx, client, bundle, failedLaunchers, record); err != nil {
		return err
	}
	if err := applyAgentRoutes(ctx, client, bundle, record); err != nil {
		return err
	}
	if err := applyVirtualKeys(ctx, client, bundle, record); err != nil {
		return err
	}

	if s.outputFormat == "json" {
		if err := s.printJSON(summary); err != nil {
			return err
		}
	} else {
		s.printGatewayApplySummary(summary)
	}
	if len(applyErrs) > 0 {
		return fmt.Errorf("apply finished with %d error(s)", len(applyErrs))
	}
	return nil
}

func checkACPLauncherReferences(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle) error {
	known := make(map[string]bool, len(bundle.ACPLaunchers))
	for _, def := range bundle.ACPLaunchers {
		known[def.ID] = true
	}
	var external []agentpkg.Agent
	for _, agent := range bundle.Agents {
		if cfg := agent.Runtime.ACP; cfg != nil && !launcher.IsBuiltin(cfg.Launcher) && !known[cfg.Launcher] {
			external = append(external, agent)
		}
	}
	if len(external) == 0 {
		return nil
	}
	items, err := client.ListACPLaunchers(ctx)
	if err != nil {
		return fmt.Errorf("check ACP launcher references: %w", err)
	}
	for _, item := range items {
		known[item.ID] = true
	}
	for _, agent := range external {
		id := agent.Runtime.ACP.Launcher
		if !known[id] {
			return fmt.Errorf("agent %q references ACP launcher %q, which must be registered on the gateway or supplied in acpLaunchers", agent.ID, id)
		}
	}
	return nil
}

func ensureProviderTypesEnabled(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle) error {
	items, err := client.ListProviderTypes(ctx)
	if err != nil {
		return err
	}
	current := map[string]bool{}
	for _, item := range items {
		current[strings.ToLower(strings.TrimSpace(item.ProviderType))] = item.Enabled
	}
	for _, item := range bundle.Providers {
		providerType := strings.ToLower(strings.TrimSpace(item.ProviderType))
		if providerType == "" {
			continue
		}
		enabled, ok := current[providerType]
		if !ok {
			return fmt.Errorf("providers[%q]: unknown provider_type %q", item.Id, providerType)
		}
		if !enabled {
			return fmt.Errorf("providers[%q]: provider_type %q is not enabled by this gateway runtime", item.Id, providerType)
		}
	}
	return nil
}

func applyProviders(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(kind, id, action string, err error)) error {
	if err := ensureProviderTypesEnabled(ctx, client, bundle); err != nil {
		return err
	}
	items, err := client.ListProviders(ctx, adminclient.ProviderListOptions{})
	if err != nil {
		return err
	}
	current := map[string]adminclient.Provider{}
	for _, item := range items {
		current[item.Id] = item
	}
	for _, desired := range bundle.Providers {
		desired = provider.NormalizeConfig(desired, desired.Id, desired.ProviderType)
		item, ok := current[desired.Id]
		if !ok {
			if _, err := client.CreateProvider(ctx, desired); err != nil {
				record("provider", desired.Id, "error", fmt.Errorf("provider %q create: %w", desired.Id, err))
			} else {
				record("provider", desired.Id, "create", nil)
			}
			continue
		}
		currentCfg := provider.NormalizeConfig(item.ProviderConfig, item.Id, item.ProviderType)
		if providerConfigsEqual(currentCfg, desired) {
			record("provider", desired.Id, "skip", nil)
			continue
		}
		if item.ReadOnly {
			record("provider", desired.Id, "error", fmt.Errorf("provider %q is read-only", desired.Id))
			continue
		}
		if _, err := client.UpdateProvider(ctx, desired.Id, desired); err != nil {
			record("provider", desired.Id, "error", fmt.Errorf("provider %q update: %w", desired.Id, err))
		} else {
			record("provider", desired.Id, "update", nil)
		}
	}
	return nil
}

func applyProviderModels(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(kind, id, action string, err error)) error {
	if len(bundle.ProviderModels) == 0 {
		return nil
	}
	items, err := client.ListProviderModels(ctx, adminclient.ProviderModelListOptions{})
	if err != nil {
		return err
	}
	current := map[[2]string]modelcatalog.ProviderModel{}
	for _, item := range items {
		model := item.ProviderModel
		model.Normalize()
		current[[2]string{model.ProviderID, model.UpstreamModel}] = model
	}
	for _, desired := range bundle.ProviderModels {
		desired.Normalize()
		key := providerModelKey(desired.ProviderID, desired.UpstreamModel)
		if currentModel, ok := current[[2]string{desired.ProviderID, desired.UpstreamModel}]; ok {
			readOnly := currentModel.ReadOnly
			currentModel.ReadOnly = false
			desired.ReadOnly = false
			if reflect.DeepEqual(currentModel, desired) {
				record("provider_model", key, "skip", nil)
				continue
			}
			if readOnly {
				record("provider_model", key, "error", fmt.Errorf("static ProviderModel is read-only"))
				continue
			}
			if _, err := client.UpdateProviderModel(ctx, desired.ProviderID, desired.UpstreamModel, desired); err != nil {
				record("provider_model", key, "error", fmt.Errorf("provider_model %q update: %w", key, err))
			} else {
				record("provider_model", key, "update", nil)
			}
			continue
		}
		if _, err := client.CreateProviderModel(ctx, desired); err != nil {
			record("provider_model", key, "error", fmt.Errorf("provider_model %q create: %w", key, err))
		} else {
			record("provider_model", key, "create", nil)
		}
	}
	return nil
}

func applyLLMRoutes(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(kind, id, action string, err error)) error {
	items, err := client.ListLLMRoutes(ctx, adminclient.LLMRouteListOptions{})
	if err != nil {
		return err
	}
	current := map[string]adminclient.LLMRoute{}
	for _, item := range items {
		current[item.ID] = item
	}
	for _, desired := range bundle.LLMRoutes {
		desiredConfig, err := llmroutepkg.NewLLMRouteFromConfig(desired)
		if err != nil {
			record("llm_route", desired.ID, "error", fmt.Errorf("llm route %q decode: %w", desired.ID, err))
			continue
		}
		item, ok := current[desired.ID]
		if !ok {
			desiredConfig = normalizeComparableLLMRoute(desiredConfig)
			if _, err := client.CreateLLMRoute(ctx, desiredConfig); err != nil {
				record("llm_route", desired.ID, "error", fmt.Errorf("llm route %q create: %w", desired.ID, err))
			} else {
				record("llm_route", desired.ID, "create", nil)
			}
			continue
		}
		currentLLMRoute, err := item.LLMRoute()
		if err != nil {
			record("llm_route", desired.ID, "error", fmt.Errorf("llm route %q decode current config: %w", desired.ID, err))
			continue
		}
		currentLLMRoute = normalizeComparableLLMRoute(currentLLMRoute)
		desiredLLMRoute := normalizeComparableLLMRoute(desiredConfig)
		if reflect.DeepEqual(currentLLMRoute, desiredLLMRoute) {
			record("llm_route", desired.ID, "skip", nil)
			continue
		}
		if item.ReadOnly {
			record("llm_route", desired.ID, "error", fmt.Errorf("llm route %q is read-only", desired.ID))
			continue
		}
		desiredConfig = normalizeComparableLLMRoute(desiredConfig)
		if _, err := client.UpdateLLMRoute(ctx, desired.ID, desiredConfig); err != nil {
			record("llm_route", desired.ID, "error", fmt.Errorf("llm route %q update: %w", desired.ID, err))
		} else {
			record("llm_route", desired.ID, "update", nil)
		}
	}
	return nil
}

func applyVirtualKeys(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(kind, id, action string, err error)) error {
	items, err := client.ListVirtualKeys(ctx, adminclient.VirtualKeyListOptions{})
	if err != nil {
		return err
	}
	current := map[string]adminclient.VirtualKey{}
	ambiguous := map[string]bool{}
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			record("virtual_key", "", "error", fmt.Errorf("virtual_key has empty id"))
			continue
		}
		if _, exists := current[id]; exists {
			ambiguous[id] = true
			record("virtual_key", id, "error", fmt.Errorf("virtual_key id %q is ambiguous", id))
			continue
		}
		current[id] = item
	}
	for _, desired := range bundle.VirtualKeys {
		id := desired.ID
		lookupID := strings.TrimSpace(id)
		if ambiguous[lookupID] {
			continue
		}
		item, ok := current[lookupID]
		// Bundle validation compares trimmed IDs, but Admin stores the exact ID.
		// Never create a colliding key or change a different identity.
		if ok && item.ID != id {
			record("virtual_key", id, "error", fmt.Errorf("virtual_key id %q differs from an existing id only by whitespace", id))
			continue
		}
		if !ok {
			req := bundleVirtualKeyConfig(desired)
			if _, err := client.CreateVirtualKey(ctx, req); err != nil {
				record("virtual_key", id, "error", fmt.Errorf("virtual_key %q create: %w", id, err))
			} else {
				record("virtual_key", id, "create", nil)
			}
			continue
		}
		currentKey := normalizeComparableVirtualKey(item.VirtualKey)
		desiredKey := normalizeComparableVirtualKey(desired.ToRuntimeVirtualKey(item.Key))
		if reflect.DeepEqual(currentKey, desiredKey) {
			record("virtual_key", id, "skip", nil)
			continue
		}
		if item.ReadOnly {
			record("virtual_key", id, "error", fmt.Errorf("virtual_key %q is read-only", id))
			continue
		}
		req := bundleVirtualKeyConfig(desired)
		if _, err := client.UpdateVirtualKey(ctx, item.ID, req); err != nil {
			record("virtual_key", id, "error", fmt.Errorf("virtual_key %q update: %w", id, err))
		} else {
			record("virtual_key", id, "update", nil)
		}
	}
	return nil
}

func providerConfigsEqual(a, b provider.ProviderConfig) bool {
	a = provider.NormalizeConfig(a, a.Id, a.ProviderType)
	b = provider.NormalizeConfig(b, b.Id, b.ProviderType)
	// An exported Bundle omits the store's timestamps. Rewriting an
	// unchanged provider would invalidate its runtime fingerprint.
	a.CreatedAt, a.UpdatedAt = time.Time{}, time.Time{}
	b.CreatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	// Admin can return 1 or 1000 for Bundle options written as 1.0 or 1e3.
	// Marshal for deterministic field order and omitempty semantics, then
	// compare differing number tokens without rounding through float64.
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false
	}
	if bytes.Equal(left, right) {
		return true
	}
	x, y := json.NewDecoder(bytes.NewReader(left)), json.NewDecoder(bytes.NewReader(right))
	x.UseNumber()
	y.UseNumber()
	for {
		l, le := x.Token()
		r, re := y.Token()
		if le != nil || re != nil {
			return le == io.EOF && re == io.EOF
		}
		if l == r {
			continue
		}
		ln, lok := l.(json.Number)
		rn, rok := r.(json.Number)
		if !lok || !rok {
			return false
		}
		lv, lok := new(big.Rat).SetString(ln.String())
		rv, rok := new(big.Rat).SetString(rn.String())
		if !lok || !rok || lv.Cmp(rv) != 0 {
			return false
		}
	}
}

func sameConfigJSON[T any](current, desired T) bool {
	a, err := json.Marshal(current)
	if err != nil {
		return false
	}
	b, err := json.Marshal(desired)
	return err == nil && bytes.Equal(a, b)
}

func normalizeComparableLLMRoute(route llmroutepkg.LLMRoute) llmroutepkg.LLMRoute {
	route.Normalize()
	route.CreatedAt = time.Time{}
	route.UpdatedAt = time.Time{}
	return route
}

func normalizeComparableVirtualKey(key virtualkeypkg.VirtualKey) virtualkeypkg.VirtualKey {
	sort.Strings(key.AllowedRouteIDs)
	if len(key.AllowedRouteIDs) == 0 {
		key.AllowedRouteIDs = nil
	}
	key.CreatedAt = time.Time{}
	key.UpdatedAt = time.Time{}
	if key.ExpiresAt.IsZero() {
		key.ExpiresAt = time.Time{}
	}
	return key
}

func bundleVirtualKeyConfig(key bundlepkg.BundleVirtualKey) adminclient.VirtualKeyConfig {
	return adminclient.VirtualKeyConfig{
		ID:              key.ID,
		Tag:             key.Tag,
		Description:     key.Description,
		Disabled:        key.Disabled,
		AllowedRouteIDs: append([]string(nil), key.AllowedRouteIDs...),
		RateLimits:      key.RateLimits,
		StatusMessage:   key.StatusMessage,
		ExpiresAt:       key.ExpiresAt,
	}
}

func applyConnectors(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(kind, id, action string, err error)) error {
	items, err := client.ListConnectors(ctx)
	if err != nil {
		return err
	}
	current := map[string]adminclient.ConnectorView{}
	for _, item := range items {
		current[item.ID] = item
	}
	for _, desired := range bundle.Connectors {
		desired.Normalize()
		id := desired.ID
		item, ok := current[id]
		if !ok {
			if _, err := client.CreateConnector(ctx, desired); err != nil {
				record("connector", id, "error", fmt.Errorf("connector %q create: %w", id, err))
			} else {
				record("connector", id, "create", nil)
			}
			continue
		}
		if item.ReadOnly {
			record("connector", id, "error", fmt.Errorf("connector %q is read-only", id))
			continue
		}
		current := normalizeComparableConnector(item.ConnectorConfig)
		desiredNorm := normalizeComparableConnector(desired)
		if reflect.DeepEqual(current, desiredNorm) {
			record("connector", id, "skip", nil)
			continue
		}
		if _, err := client.UpdateConnector(ctx, id, desired); err != nil {
			record("connector", id, "error", fmt.Errorf("connector %q update: %w", id, err))
		} else {
			record("connector", id, "update", nil)
		}
	}
	return nil
}

func applyMCPRoutes(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(kind, id, action string, err error)) error {
	items, err := client.ListMCPRoutes(ctx)
	if err != nil {
		return err
	}
	current := map[string]adminclient.MCPRouteView{}
	for _, item := range items {
		current[item.ID] = item
	}
	for _, desired := range bundle.MCPRoutes {
		desired.Normalize()
		desired.CreatedAt = time.Time{}
		desired.UpdatedAt = time.Time{}
		id := desired.ID
		item, ok := current[id]
		if !ok {
			if _, err := client.CreateMCPRoute(ctx, desired); err != nil {
				record("mcp_route", id, "error", fmt.Errorf("mcp_route %q create: %w", id, err))
			} else {
				record("mcp_route", id, "create", nil)
			}
			continue
		}
		if item.ReadOnly {
			record("mcp_route", id, "error", fmt.Errorf("mcp_route %q is read-only", id))
			continue
		}
		currentNorm := normalizeComparableMCPRoute(item.MCPRoute)
		desiredNorm := normalizeComparableMCPRoute(desired)
		if reflect.DeepEqual(currentNorm, desiredNorm) {
			record("mcp_route", id, "skip", nil)
			continue
		}
		if _, err := client.UpdateMCPRoute(ctx, id, desired); err != nil {
			record("mcp_route", id, "error", fmt.Errorf("mcp_route %q update: %w", id, err))
		} else {
			record("mcp_route", id, "update", nil)
		}
	}
	return nil
}

func applyAgentRoutes(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(kind, id, action string, err error)) error {
	items, err := client.ListAgentRoutes(ctx)
	if err != nil {
		return err
	}
	current := map[string]adminclient.AgentRouteView{}
	for _, item := range items {
		current[item.ID] = item
	}
	for _, desired := range bundle.AgentRoutes {
		desired.Normalize()
		desired.CreatedAt = time.Time{}
		desired.UpdatedAt = time.Time{}
		id := desired.ID
		item, ok := current[id]
		if !ok {
			if _, err := client.CreateAgentRoute(ctx, desired); err != nil {
				record("agent_route", id, "error", fmt.Errorf("agent_route %q create: %w", id, err))
			} else {
				record("agent_route", id, "create", nil)
			}
			continue
		}
		if item.ReadOnly {
			record("agent_route", id, "error", fmt.Errorf("agent_route %q is read-only", id))
			continue
		}
		currentNorm := normalizeComparableAgentRoute(item.AgentRouteConfig)
		desiredNorm := normalizeComparableAgentRoute(desired)
		if reflect.DeepEqual(currentNorm, desiredNorm) {
			record("agent_route", id, "skip", nil)
			continue
		}
		if _, err := client.UpdateAgentRoute(ctx, id, desired); err != nil {
			record("agent_route", id, "error", fmt.Errorf("agent_route %q update: %w", id, err))
		} else {
			record("agent_route", id, "update", nil)
		}
	}
	return nil
}

func applyAgents(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, failedLaunchers map[string]bool, record func(kind, id, action string, err error)) error {
	if len(bundle.Agents) == 0 {
		return nil
	}
	items, err := client.ListAgents(ctx)
	if err != nil {
		return err
	}
	refs, err := loadAgentApplyReferences(ctx, client)
	if err != nil {
		return err
	}
	current := map[string]adminclient.AgentView{}
	for _, item := range items {
		current[item.ID] = item
	}
	for _, desired := range bundle.Agents {
		desired.Normalize()
		id := desired.ID
		if cfg := desired.Runtime.ACP; cfg != nil && failedLaunchers[cfg.Launcher] {
			record("agent", id, "error", fmt.Errorf("agent %q: applying ACP launcher %q failed", id, cfg.Launcher))
			continue
		}
		if err := refs.validate(desired); err != nil {
			record("agent", id, "error", err)
			continue
		}
		item, ok := current[id]
		if !ok {
			if _, err := client.CreateAgent(ctx, desired); err != nil {
				record("agent", id, "error", fmt.Errorf("agent %q create: %w", id, err))
			} else {
				record("agent", id, "create", nil)
			}
			continue
		}
		if agentConfigsEqual(item.Agent, desired) {
			record("agent", id, "skip", nil)
			continue
		}
		if _, err := client.UpdateAgent(ctx, id, desired); err != nil {
			record("agent", id, "error", fmt.Errorf("agent %q update: %w", id, err))
		} else {
			record("agent", id, "update", nil)
		}
	}
	return nil
}

type agentApplyReferences struct {
	providers  map[string]struct{}
	connectors map[string]struct{}
	llmRoutes  map[string]struct{}
	mcpRoutes  map[string]struct{}
}

func loadAgentApplyReferences(ctx context.Context, client *adminclient.Client) (*agentApplyReferences, error) {
	providers, err := client.ListProviders(ctx, adminclient.ProviderListOptions{})
	if err != nil {
		return nil, err
	}
	connectors, err := client.ListConnectors(ctx)
	if err != nil {
		return nil, err
	}
	llmRoutes, err := client.ListLLMRoutes(ctx, adminclient.LLMRouteListOptions{})
	if err != nil {
		return nil, err
	}
	mcpRoutes, err := client.ListMCPRoutes(ctx)
	if err != nil {
		return nil, err
	}
	refs := &agentApplyReferences{
		providers:  map[string]struct{}{},
		connectors: map[string]struct{}{},
		llmRoutes:  map[string]struct{}{},
		mcpRoutes:  map[string]struct{}{},
	}
	for _, item := range providers {
		refs.providers[item.Id] = struct{}{}
	}
	for _, item := range connectors {
		refs.connectors[item.ID] = struct{}{}
	}
	for _, item := range llmRoutes {
		refs.llmRoutes[item.ID] = struct{}{}
	}
	for _, item := range mcpRoutes {
		refs.mcpRoutes[item.ID] = struct{}{}
	}
	return refs, nil
}

func (r *agentApplyReferences) validate(a agentpkg.Agent) error {
	if r == nil {
		return nil
	}
	var missing []string
	check := func(kind string, ids []string, present map[string]struct{}) {
		for _, id := range ids {
			if strings.TrimSpace(id) == "" {
				continue
			}
			if _, ok := present[id]; !ok {
				missing = append(missing, fmt.Sprintf("%s %q", kind, id))
			}
		}
	}
	check("provider_id", a.Resources.ProviderIDs, r.providers)
	check("connector_id", a.Resources.ConnectorIDs, r.connectors)
	check("llm_route_id", a.Routes.LLMRouteIDs, r.llmRoutes)
	check("mcp_route_id", a.Routes.MCPRouteIDs, r.mcpRoutes)
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("agent %q has dangling reference(s): %s", a.ID, strings.Join(missing, ", "))
	}
	return nil
}

// Compare the normalized Admin payloads. Empty optional lists (including
// nested tool selections) disappear on the wire. Rewriting an equivalent
// Agent would retire pending approvals just by changing its timestamp.
func agentConfigsEqual(current, desired agentpkg.Agent) bool {
	return sameConfigJSON(normalizeComparableAgent(current), normalizeComparableAgent(desired))
}

func normalizeComparableAgent(a agentpkg.Agent) agentpkg.Agent {
	a.Normalize()
	a.CreatedAt = time.Time{}
	a.UpdatedAt = time.Time{}
	return a
}

func normalizeComparableAgentRoute(cfg agentroute.AgentRouteConfig) agentroute.AgentRouteConfig {
	cfg.Normalize()
	cfg.CreatedAt = time.Time{}
	cfg.UpdatedAt = time.Time{}
	return cfg
}

func normalizeComparableConnector(cfg connectorpkg.ConnectorConfig) connectorpkg.ConnectorConfig {
	cfg.Normalize()
	cfg.CreatedAt = time.Time{}
	cfg.UpdatedAt = time.Time{}
	return cfg
}

func normalizeComparableMCPRoute(cfg mcproute.MCPRoute) mcproute.MCPRoute {
	cfg.Normalize()
	cfg.CreatedAt = time.Time{}
	cfg.UpdatedAt = time.Time{}
	return cfg
}

func providerModelKey(providerID, upstreamModel string) string {
	return strings.TrimSpace(providerID) + "/" + strings.TrimSpace(upstreamModel)
}

func (s *commandState) printGatewayApplySummary(summary gatewayApplySummary) {
	fmt.Fprintf(s.rootCmd.OutOrStdout(), "apply: %s\n", summary.File)
	for _, action := range summary.Actions {
		if action.Error != "" {
			fmt.Fprintf(s.rootCmd.OutOrStdout(), "  %s %s %s: %s\n", action.Action, action.Kind, action.ID, action.Error)
			continue
		}
		fmt.Fprintf(s.rootCmd.OutOrStdout(), "  %s %s %s\n", action.Action, action.Kind, action.ID)
	}
	fmt.Fprintf(s.rootCmd.OutOrStdout(), "summary: create=%d update=%d skip=%d error=%d\n",
		summary.Counts.Create,
		summary.Counts.Update,
		summary.Counts.Skip,
		summary.Counts.Error,
	)
}

func applyExtensions(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(string, string, string, error)) error {
	if len(bundle.Extensions) == 0 {
		return nil
	}
	current, err := client.ListExtensions(ctx)
	if err != nil {
		record("extension", "", "error", err)
		return err
	}
	byID := map[string]extension.Envelope{}
	for _, e := range current {
		byID[e.ModuleID] = e
	}
	for _, e := range bundle.Extensions {
		action := "create"
		if old, ok := byID[e.ModuleID]; ok {
			action = "update"
			want, wantErr := extension.DecodeObject(e.Config)
			have, haveErr := extension.DecodeObject(old.Config)
			if wantErr == nil && haveErr == nil && e.SchemaVersion == old.SchemaVersion && reflect.DeepEqual(want, have) {
				record("extension", e.ModuleID, "skip", nil)
				continue
			}
		}
		if _, err := client.PutExtension(ctx, e); err != nil {
			record("extension", e.ModuleID, "error", err)
			return fmt.Errorf("extension apply stopped after partial mutations: %w", err)
		}
		record("extension", e.ModuleID, action, nil)
	}
	return nil
}

func applyLogicalModels(ctx context.Context, client *adminclient.Client, bundle *bundlepkg.GatewayBundle, record func(kind, id, action string, err error)) error {
	items, err := client.ListLogicalModels(ctx)
	if err != nil {
		return err
	}
	current := map[string]modelcatalog.LogicalModel{}
	for _, m := range items {
		m.Normalize()
		current[m.ID] = m
	}
	for _, m := range bundle.LogicalModels {
		m.Normalize()
		old, exists := current[m.ID]
		readOnly := old.ReadOnly
		old.ReadOnly = false
		m.ReadOnly = false
		if exists && reflect.DeepEqual(old, m) {
			record("logical_model", m.ID, "skip", nil)
			continue
		}
		if exists && readOnly {
			record("logical_model", m.ID, "error", fmt.Errorf("static LogicalModel is read-only"))
			continue
		}
		action := "create"
		if exists {
			action = "update"
			_, err = client.UpdateLogicalModel(ctx, m.ID, m)
		} else {
			_, err = client.CreateLogicalModel(ctx, m)
		}
		if err != nil {
			record("logical_model", m.ID, "error", err)
		} else {
			record("logical_model", m.ID, action, nil)
		}
	}
	return nil
}
