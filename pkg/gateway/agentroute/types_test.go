package agentroute

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
)

func TestNormalizeGeneratesDeterministicID(t *testing.T) {
	cases := []struct {
		name       string
		agentID    string
		pathPrefix string
		wantID     string
	}{
		{"path prefix slugified", "reviewer", "/agents/reviewer", "agent:reviewer:agents-reviewer"},
		{"root path", "reviewer", "/", "agent:reviewer:root"},
		{"empty path", "reviewer", "", "agent:reviewer:root"},
		{"mixed case collapses", "worker", "/Agents/V1//run", "agent:worker:agents-v1-run"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := AgentRouteConfig{
				RouteMetadata: RouteMetadata{MatchPolicy: RouteMatch{PathPrefix: tc.pathPrefix}},
				AgentID:       tc.agentID,
			}
			cfg.Normalize()
			if cfg.ID != tc.wantID {
				t.Fatalf("generated id = %q, want %q", cfg.ID, tc.wantID)
			}
			if cfg.Kind != routecore.RouteKindAgent || cfg.Protocol != routecore.RouteProtocolAT {
				t.Fatalf("normalized kind/protocol = %q/%q", cfg.Kind, cfg.Protocol)
			}
		})
	}
}

func TestNormalizeKeepsExplicitIDAndTrims(t *testing.T) {
	cfg := AgentRouteConfig{
		RouteMetadata: RouteMetadata{
			ID:          "  my-route  ",
			Kind:        routecore.RouteKindLLM,
			Protocol:    routecore.RouteProtocolOpenAI,
			MatchPolicy: RouteMatch{PathPrefix: " /agents/x ", Host: " example.com "},
		},
		AgentID: "  worker  ",
	}
	cfg.Normalize()
	if cfg.ID != "my-route" || cfg.AgentID != "worker" {
		t.Fatalf("normalized id/agent = %q/%q", cfg.ID, cfg.AgentID)
	}
	// Kind is fixed, while an explicit protocol is retained for fail-closed
	// validation instead of being silently rewritten.
	if cfg.Kind != routecore.RouteKindAgent || cfg.Protocol != routecore.RouteProtocolOpenAI {
		t.Fatalf("normalized kind/protocol = %q/%q", cfg.Kind, cfg.Protocol)
	}
	if cfg.MatchPolicy.PathPrefix != "/agents/x" || cfg.MatchPolicy.Host != "example.com" {
		t.Fatalf("normalized match = %+v", cfg.MatchPolicy)
	}
}

func TestConfigRoundTripThroughPersistedShape(t *testing.T) {
	cfg := AgentRouteConfig{
		RouteMetadata: RouteMetadata{
			Description: "reviewer ingress",
			MatchPolicy: RouteMatch{PathPrefix: "/agents/reviewer", Methods: []string{"POST", "GET"}},
			AuthPolicy:  RouteAuthPolicy{RequireVirtualKey: true},
		},
		AgentID: "reviewer",
	}
	cfg.Normalize()
	stored, err := cfg.ToConfig()
	if err != nil {
		t.Fatalf("ToConfig: %v", err)
	}
	if stored.Kind != routecore.RouteKindAgent || stored.Protocol != routecore.RouteProtocolAT {
		t.Fatalf("stored kind/protocol = %q/%q", stored.Kind, stored.Protocol)
	}
	var target struct {
		Kind    routecore.RouteTargetPolicyKind `json:"kind"`
		AgentID string                          `json:"agent_id"`
	}
	if err := json.Unmarshal(stored.TargetPolicy, &target); err != nil {
		t.Fatalf("decode target policy: %v", err)
	}
	if target.Kind != routecore.RouteTargetPolicyKindAgent || target.AgentID != "reviewer" {
		t.Fatalf("target policy = %+v", target)
	}

	decoded, err := NewAgentRouteFromConfig(stored)
	if err != nil {
		t.Fatalf("NewAgentRouteFromConfig: %v", err)
	}
	if decoded.ID != cfg.ID || decoded.AgentID != "reviewer" || decoded.Description != "reviewer ingress" {
		t.Fatalf("round trip = %+v, want %+v", decoded, cfg)
	}
	if !decoded.AuthPolicy.RequireVirtualKey {
		t.Fatal("round trip lost auth policy")
	}

	route, err := NewAgentRouteFromConfig(stored)
	if err != nil {
		t.Fatalf("NewAgentRouteFromConfig: %v", err)
	}
	if route.AgentID != "reviewer" || route.ID != cfg.ID {
		t.Fatalf("runtime route = %+v", route)
	}

	// JSON round trip through the expanded admin shape.
	raw, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var fromJSON AgentRouteConfig
	if err := json.Unmarshal(raw, &fromJSON); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if fromJSON.ID != cfg.ID || fromJSON.AgentID != "reviewer" {
		t.Fatalf("json round trip = %+v", fromJSON)
	}
}

func TestDecodeStoredAgentRoute(t *testing.T) {
	stored := RouteConfig{
		ID:           "agent:reviewer:root",
		Kind:         routecore.RouteKindAgent,
		Protocol:     routecore.RouteProtocolAT,
		TargetPolicy: json.RawMessage(`{"kind":"agent","agent_id":"reviewer"}`),
	}
	data, err := json.Marshal(stored)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	decoded, err := DecodeStoredAgentRoute(data)
	if err != nil {
		t.Fatalf("DecodeStoredAgentRoute: %v", err)
	}
	cfg, ok := decoded.(*AgentRouteConfig)
	if !ok || cfg.AgentID != "reviewer" || cfg.ID != "agent:reviewer:root" {
		t.Fatalf("decoded = %#v", decoded)
	}
}

func TestDecodeTargetAgentIDRejectsForeignTargetKind(t *testing.T) {
	// A foreign target-policy kind on a kind=agent route fails closed instead
	// of silently lending its agent_id to attribution or target validation.
	if _, err := DecodeTargetAgentID(json.RawMessage(`{"kind":"connector","agent_id":"reviewer"}`)); err == nil {
		t.Fatal("foreign target policy kind was accepted")
	}
	// The canonical shape and a kind-less policy still decode.
	for _, raw := range []string{
		`{"kind":"agent","agent_id":"reviewer"}`,
		`{"agent_id":"reviewer"}`,
	} {
		agentID, err := DecodeTargetAgentID(json.RawMessage(raw))
		if err != nil || agentID != "reviewer" {
			t.Fatalf("DecodeTargetAgentID(%s) = %q, %v", raw, agentID, err)
		}
	}
	stored := RouteConfig{
		ID:           "agent:reviewer:root",
		Kind:         routecore.RouteKindAgent,
		Protocol:     routecore.RouteProtocolAT,
		TargetPolicy: json.RawMessage(`{"kind":"logical-model","agent_id":"reviewer"}`),
	}
	data, err := json.Marshal(stored)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := DecodeStoredAgentRoute(data); err == nil {
		t.Fatal("stored route with a foreign target kind was decoded")
	}
}

// TestMatcherPriorityAcrossRouteFamilies proves the shared matcher treats
// kind=agent like every other family: longest path prefix wins regardless of
// kind, and same-prefix collisions surface deterministically by score.
func TestMatcherPriorityAcrossRouteFamilies(t *testing.T) {
	mk := func(id string, kind routecore.RouteKind, protocol routecore.RouteProtocol, prefix string) routecore.RouteConfig {
		return routecore.RouteConfig{ID: id, Kind: kind, Protocol: protocol, MatchPolicy: routecore.RouteMatchPolicy{PathPrefix: prefix}}
	}
	routes := []routecore.RouteConfig{
		mk("llm", routecore.RouteKindLLM, routecore.RouteProtocolOpenAI, "/v1"),
		mk("mcp", routecore.RouteKindMCP, routecore.RouteProtocolMCP, "/mcp"),
		mk("agent", routecore.RouteKindAgent, routecore.RouteProtocolAT, "/agents/reviewer"),
	}
	cases := []struct {
		path string
		want string
	}{
		{"/agents/reviewer/turn", "agent"},
		{"/v1/chat/completions", "llm"},
		{"/mcp/tools", "mcp"},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("POST", tc.path, nil)
		matched, ok, err := routecore.MatchRouteConfigs(routes, r)
		if err != nil {
			t.Fatal(err)
		}
		if !ok || matched.ID != tc.want {
			t.Fatalf("match %q = %q (ok=%v), want %q", tc.path, matched.ID, ok, tc.want)
		}
	}
}

type staticAgentLookup map[string]bool

func (l staticAgentLookup) HasAgent(id string) bool { return l[id] }

type staticProxyLookup map[string]error

func (l staticProxyLookup) A2AProxyReady(id string) error { return l[id] }

// memoryRouteStore is a minimal in-memory route ConfigStore for resolver tests.
type memoryRouteStore struct {
	items map[string]routecore.RouteConfig
}

func newMemoryRouteStore() *memoryRouteStore {
	return &memoryRouteStore{items: map[string]routecore.RouteConfig{}}
}

func (s *memoryRouteStore) unwrap(obj any) (routecore.RouteConfig, error) {
	if u, ok := obj.(configstore.ObjectUnwrapper); ok {
		obj = u.ConfigStoreObject()
	}
	switch cfg := obj.(type) {
	case *routecore.RouteConfig:
		return *cfg, nil
	case routecore.RouteConfig:
		return cfg, nil
	default:
		return routecore.RouteConfig{}, fmt.Errorf("unexpected route object %T", obj)
	}
}

func (s *memoryRouteStore) Create(_ context.Context, obj any) error {
	cfg, err := s.unwrap(obj)
	if err != nil {
		return err
	}
	if _, exists := s.items[cfg.ID]; exists {
		return fmt.Errorf("route %q already exists", cfg.ID)
	}
	s.items[cfg.ID] = cfg
	return nil
}

func (s *memoryRouteStore) Update(_ context.Context, obj any) error {
	cfg, err := s.unwrap(obj)
	if err != nil {
		return err
	}
	s.items[cfg.ID] = cfg
	return nil
}

func (s *memoryRouteStore) Delete(_ context.Context, keyParts ...any) error {
	delete(s.items, fmt.Sprint(keyParts[0]))
	return nil
}

func (s *memoryRouteStore) Get(_ context.Context, keyParts ...any) (any, error) {
	cfg, ok := s.items[fmt.Sprint(keyParts[0])]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	out := cfg
	return &out, nil
}

func (s *memoryRouteStore) List(_ context.Context) ([]any, error) {
	out := make([]any, 0, len(s.items))
	for _, cfg := range s.items {
		cloned := cfg
		out = append(out, &cloned)
	}
	return out, nil
}

func (s *memoryRouteStore) ListByTag(ctx context.Context, _ string) ([]any, error) {
	return s.List(ctx)
}

func (s *memoryRouteStore) ListByTagPrefix(ctx context.Context, _ string) ([]any, error) {
	return s.List(ctx)
}

func (s *memoryRouteStore) GetByIndex(context.Context, string, any) (any, error) {
	return nil, configstore.ErrNotFound
}

func TestResolverValidatesTarget(t *testing.T) {
	ctx := context.Background()
	store := newMemoryRouteStore()
	manager := routecore.NewRouteConfigManager(store)
	manager.InitStaticRoutes(nil)
	resolver := NewAgentRouteResolver(manager)
	resolver.SetAgentLookup(staticAgentLookup{"reviewer": true, "disabled-agent": true})

	build := func(agentID, prefix string) routecore.RouteConfig {
		cfg := AgentRouteConfig{
			RouteMetadata: RouteMetadata{MatchPolicy: RouteMatch{PathPrefix: prefix}},
			AgentID:       agentID,
		}
		cfg.Normalize()
		stored, err := cfg.ToConfig()
		if err != nil {
			t.Fatalf("ToConfig: %v", err)
		}
		return stored
	}

	// Missing agent_id is rejected.
	empty := build("", "/agents/none")
	empty.ID = "agent:none:root"
	if err := resolver.CreateConfig(ctx, empty, "test"); err == nil {
		t.Fatal("CreateConfig accepted an empty agent_id target")
	}
	// Unknown target agent is rejected.
	if err := resolver.CreateConfig(ctx, build("ghost", "/agents/ghost"), "test"); err == nil {
		t.Fatal("CreateConfig accepted an unknown target agent")
	}
	// Existing (possibly disabled or non-executable) targets are valid:
	// management validity is separate from execution availability.
	if err := resolver.CreateConfig(ctx, build("disabled-agent", "/agents/disabled"), "test"); err != nil {
		t.Fatalf("CreateConfig(disabled target): %v", err)
	}
	reviewer := build("reviewer", "/agents/reviewer")
	legacy := reviewer
	legacy.Protocol = "agent"
	if err := resolver.CreateConfig(ctx, legacy, "test"); err == nil {
		t.Fatal("CreateConfig accepted the removed protocol")
	}
	if err := resolver.CreateConfig(ctx, reviewer, "test"); err != nil {
		t.Fatalf("CreateConfig(reviewer): %v", err)
	}
	if got := store.items[reviewer.ID].Protocol; got != RouteProtocolAT {
		t.Fatalf("created protocol = %q, want %q", got, RouteProtocolAT)
	}
	// Updates re-validate the target.
	if err := resolver.UpdateConfig(ctx, "agent:reviewer:agents-reviewer", build("ghost", "/agents/reviewer")); err == nil {
		t.Fatal("UpdateConfig accepted an unknown target agent")
	}
	if err := resolver.UpdateConfig(ctx, reviewer.ID, legacy); err == nil {
		t.Fatal("UpdateConfig accepted the removed protocol")
	}
	if got := store.items[reviewer.ID].Protocol; got != RouteProtocolAT {
		t.Fatalf("updated protocol = %q, want %q", got, RouteProtocolAT)
	}

	route, err := resolver.ResolveByID(ctx, "agent:reviewer:agents-reviewer")
	if err != nil {
		t.Fatalf("ResolveByID: %v", err)
	}
	if route == nil || route.AgentID != "reviewer" || route.Protocol != RouteProtocolAT {
		t.Fatalf("resolved route = %+v", route)
	}
}

func TestResolverValidatesA2AProtocolTargetAndMethods(t *testing.T) {
	ctx := context.Background()
	manager := routecore.NewRouteConfigManager(newMemoryRouteStore())
	manager.InitStaticRoutes(nil)
	resolver := NewAgentRouteResolver(manager)
	resolver.SetAgentLookup(staticAgentLookup{"remote": true})
	resolver.SetA2AProxyLookup(staticProxyLookup{"remote": nil})
	build := func(host string, methods []string) routecore.RouteConfig {
		cfg := AgentRouteConfig{RouteMetadata: RouteMetadata{
			Protocol: RouteProtocolA2A, MatchPolicy: RouteMatch{Host: host, PathPrefix: "/remote", Methods: methods},
		}, AgentID: "remote"}
		cfg.Normalize()
		stored, err := cfg.ToConfig()
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	if err := resolver.CreateConfig(ctx, build("", nil), ""); err == nil {
		t.Fatal("A2A route without trusted host accepted")
	}
	if err := resolver.CreateConfig(ctx, build("gateway.example", []string{"POST"}), ""); err == nil {
		t.Fatal("POST-only A2A route accepted")
	}
	valid := build("gateway.example", []string{"GET", "POST"})
	if err := resolver.CreateConfig(ctx, valid, ""); err != nil {
		t.Fatalf("valid A2A route rejected: %v", err)
	}
	resolved, err := resolver.ResolveByID(ctx, valid.ID)
	if err != nil || resolved.Protocol != RouteProtocolA2A {
		t.Fatalf("resolved A2A route = %#v, %v", resolved, err)
	}
}
