package ctlcmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	adminclient "github.com/agent-guide/agent-gateway/pkg/admin/client"
	"github.com/agent-guide/agent-gateway/pkg/extension"
	"github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
	bundlepkg "github.com/agent-guide/agent-gateway/pkg/gateway/bundle"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

func TestProviderConfigsEqualIgnoresManagedTimestamps(t *testing.T) {
	desired := provider.ProviderConfig{Id: "model", ProviderType: "openai", APIKey: "first"}
	stored := desired
	stored.Defaults()
	stored.CreatedAt = time.Now().UTC()
	stored.UpdatedAt = stored.CreatedAt.Add(time.Minute)
	if !providerConfigsEqual(stored, desired) {
		t.Fatal("reapplying the same provider would cause a write")
	}
	desired.APIKey = "rotated"
	if providerConfigsEqual(stored, desired) {
		t.Fatal("a credential change must still update the provider")
	}
}

func TestProviderConfigsEqualComparesOptionValuesOnTheWire(t *testing.T) {
	current := provider.ProviderConfig{Id: "chat", ProviderType: "claudecode"}
	desired := current
	desired.Options = map[string]any{}
	if !providerConfigsEqual(current, desired) {
		t.Error("empty options would force a provider update")
	}
	// Go callers can populate options with native numeric types. The
	// Bundle decoder preserves json.Number until it sends the request.
	current.Options = map[string]any{"context_window": float64(1000000)}
	desired.Options["context_window"] = json.Number("1000000")
	if !providerConfigsEqual(current, desired) {
		t.Error("reapplying an exported context_window would force a provider update")
	}
	desired.Options["context_window"] = json.Number("2000000")
	if providerConfigsEqual(current, desired) {
		t.Error("a changed context_window must be sent")
	}
	current.Options["context_window"] = float64(9007199254740992)
	desired.Options["context_window"] = json.Number("9007199254740993")
	if providerConfigsEqual(current, desired) {
		t.Error("comparison rounded away an integer change")
	}
	current.Options = map[string]any{"nested": []any{1.0, map[string]any{"max_tokens": 1000}, 0.125}}
	desired.Options = map[string]any{"nested": []any{json.Number("1.0"), map[string]any{"max_tokens": json.Number("1e3")}, json.Number("125e-3")}}
	if !providerConfigsEqual(current, desired) {
		t.Fatal("equivalent decimal and exponent forms forced an update")
	}
	for _, value := range []any{"0.125", nil, json.Number("0.125000000000000001")} {
		desired.Options["nested"].([]any)[2] = value
		if providerConfigsEqual(current, desired) {
			t.Fatalf("missed option change to %#v", value)
		}
	}
}

func TestApplyAgentRoutesStripsExportedManagedTimestamps(t *testing.T) {
	created := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/agents/routes":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/admin/agents/routes":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if _, ok := body["created_at"]; ok {
				t.Fatalf("create body retained created_at: %#v", body)
			}
			if _, ok := body["updated_at"]; ok {
				t.Fatalf("create body retained updated_at: %#v", body)
			}
			created = true
			w.WriteHeader(http.StatusCreated)
			body["source"] = "store"
			body["read_only"] = false
			_ = json.NewEncoder(w).Encode(body)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	now := time.Now().UTC()
	bundle := &bundlepkg.GatewayBundle{AgentRoutes: []agentroute.AgentRouteConfig{{
		RouteMetadata: agentroute.RouteMetadata{
			ID: "agent:reviewer:review", MatchPolicy: agentroute.RouteMatch{PathPrefix: "/review"},
			CreatedAt: now, UpdatedAt: now,
		},
		AgentID: "reviewer",
	}}}
	client := adminclient.New(adminclient.Config{BaseURL: srv.URL})
	var applyErr error
	if err := applyAgentRoutes(context.Background(), client, bundle, func(_, _, _ string, err error) { applyErr = err }); err != nil {
		t.Fatal(err)
	}
	if applyErr != nil {
		t.Fatal(applyErr)
	}
	if !created {
		t.Fatal("AgentRouteConfig create was not called")
	}
}

func TestApplyExtensionsPreservesLargeIntegerChanges(t *testing.T) {
	for _, tc := range []struct{ name, stored, desired, action string }{
		{"different", `{"epoch":9007199254740992}`, `{"epoch":9007199254740993}`, "update"},
		{"negative", `{"epoch":-9223372036854775808}`, `{"epoch":-9223372036854775807}`, "update"},
		{"unchanged", `{"epoch":9007199254740993}`, `{"epoch":9007199254740993}`, "skip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "example.fixture.numeric"
			writes := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/admin/extensions" {
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []extension.Envelope{{ModuleID: id, SchemaVersion: 1, Config: json.RawMessage(tc.stored)}}})
					return
				}
				if r.Method == http.MethodPut && r.URL.Path == "/admin/extensions/"+id {
					writes++
					var e extension.Envelope
					if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
						t.Error(err)
					}
					if string(e.Config) != tc.desired {
						t.Errorf("changed numeric payload: %s", e.Config)
					}
					_ = json.NewEncoder(w).Encode(e)
					return
				}
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()
			bundle := &bundlepkg.GatewayBundle{Extensions: []extension.Envelope{{ModuleID: id, SchemaVersion: 1, Config: json.RawMessage(tc.desired)}}}
			action := ""
			err := applyExtensions(context.Background(), adminclient.New(adminclient.Config{BaseURL: srv.URL}), bundle, func(_, _, a string, err error) {
				if err != nil {
					t.Error(err)
				}
				action = a
			})
			if err != nil {
				t.Fatal(err)
			}
			if action != tc.action {
				t.Fatalf("action=%s want %s", action, tc.action)
			}
			if (writes == 1) != (tc.action == "update") {
				t.Fatalf("writes=%d", writes)
			}
		})
	}
}

func TestApplyVirtualKeysComparesEffectiveGrants(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"items":[{"id":"vk","key":"generated","disabled":true,"route_grant_required":true}]}`))
			return
		}
		if r.Method != http.MethodPut || r.URL.Path != "/admin/virtual_keys/vk" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		var body adminclient.VirtualKeyConfig
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.AllowedRouteIDs) != 1 || body.AllowedRouteIDs[0] != "chat" {
			t.Errorf("unexpected grant write: ids=%v err=%v", body.AllowedRouteIDs, err)
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	client := adminclient.New(adminclient.Config{BaseURL: srv.URL})
	for _, tc := range []struct {
		key  bundlepkg.BundleVirtualKey
		want string
	}{
		{bundlepkg.BundleVirtualKey{ID: "vk", Disabled: true}, "skip"},
		{bundlepkg.BundleVirtualKey{ID: "vk", Disabled: true, RouteGrantRequired: true}, "skip"},
		{bundlepkg.BundleVirtualKey{ID: "vk", AllowedRouteIDs: []string{"chat"}}, "update"},
	} {
		bundle := &bundlepkg.GatewayBundle{VirtualKeys: []bundlepkg.BundleVirtualKey{tc.key}}
		var got string
		err := applyVirtualKeys(t.Context(), client, bundle, func(_, _, action string, err error) {
			got = action
			if err != nil {
				t.Error(err)
			}
		})
		if err != nil || got != tc.want {
			t.Fatalf("action=%q, want %q, err=%v", got, tc.want, err)
		}
	}
}

func TestApplyVirtualKeysRejectsAmbiguousInventoryWithoutPrintingBearers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write for ambiguous ID: %s", r.Method)
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"vk","key":"secret-one"},{"id":" vk ","key":"secret-two"},{"id":"","key":"secret-three"}]}`))
	}))
	defer srv.Close()
	client := adminclient.New(adminclient.Config{BaseURL: srv.URL})
	bundle := &bundlepkg.GatewayBundle{VirtualKeys: []bundlepkg.BundleVirtualKey{{ID: "vk", Disabled: true}}}
	var failures int
	err := applyVirtualKeys(t.Context(), client, bundle, func(_, id, action string, err error) {
		if action != "error" || err == nil {
			t.Errorf("unexpected action %q", action)
			return
		}
		failures++
		if strings.Contains(id, "secret-") || strings.Contains(err.Error(), "secret-") {
			t.Error("apply diagnostics contain a bearer value")
		}
	})
	if err != nil || failures != 2 {
		t.Fatalf("failures=%d, err=%v", failures, err)
	}
}

func TestApplyVirtualKeysMatchesExactInventoryID(t *testing.T) {
	for _, tc := range []struct{ stored, desired, action string }{
		{"vk", " vk ", "error"},
		{" vk ", "vk", "error"},
		{" vk ", " vk ", "skip"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("unexpected %s for stored %q and desired %q", r.Method, tc.stored, tc.desired)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]string{"id": tc.stored, "key": "generated"}}})
		}))
		client := adminclient.New(adminclient.Config{BaseURL: srv.URL})
		bundle := &bundlepkg.GatewayBundle{VirtualKeys: []bundlepkg.BundleVirtualKey{{ID: tc.desired}}}
		var got string
		err := applyVirtualKeys(t.Context(), client, bundle, func(_, _, action string, err error) {
			got = action
			if (err != nil) != (tc.action == "error") {
				t.Errorf("unexpected action %q, error %v", action, err)
			}
		})
		srv.Close()
		if err != nil || got != tc.action {
			t.Errorf("stored %q desired %q: action=%q, want %q, err=%v", tc.stored, tc.desired, got, tc.action, err)
		}
	}
}

func TestApplyAgentsSkipsEquivalentToolSelections(t *testing.T) {
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/agents":
			_, _ = w.Write([]byte(`{"items":[{"id":"support","name":"Support","runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"chat"},"tools":[{"connector_id":"orders"}]}},"routes":{"llm_route_ids":["chat"]},"resources":{"connector_ids":["orders"]},"updated_at":"2026-01-01T12:00:00Z"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/llm/routes":
			_, _ = w.Write([]byte(`{"items":[{"id":"chat"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/connectors":
			_, _ = w.Write([]byte(`{"items":[{"id":"orders","type":"http_api"}]}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"items":[]}`))
		case r.Method == http.MethodPut && r.URL.Path == "/admin/agents/support":
			writes.Add(1)
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client := adminclient.New(adminclient.Config{BaseURL: srv.URL})
	bundle, err := bundlepkg.DecodeYAML([]byte(`
agents:
  - id: support
    name: Support
    runtime:
      type: builtin
      builtin:
        model: {llm_route_id: chat}
        tools:
          - connector_id: orders
            tools: []
    routes: {llm_route_ids: [chat]}
    resources: {connector_ids: [orders]}
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"skip", "update"} {
		var got string
		err := applyAgents(t.Context(), client, bundle, nil, func(_, _, action string, err error) {
			got = action
			if err != nil {
				t.Error(err)
			}
		})
		if err != nil || got != want {
			t.Fatalf("apply: %s, %v, want %s", got, err, want)
		}
		bundle.Agents[0].Runtime.Builtin.Tools[0].Tools = []string{"get_order"}
	}
	if got := writes.Load(); got != 1 {
		t.Fatalf("got %d agent writes, want only the actual change", got)
	}
}

func TestReapplyPreservesExactProviderOptions(t *testing.T) {
	const data = `providers:
  - id: local
    provider_type: openai
    options: {count: 9007199254740993, nested: [2.00, 1e03]}
`
	desired, err := bundlepkg.DecodeYAML([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/llm/provider_types":
			_, _ = w.Write([]byte(`{"items":[{"provider_type":"openai","enabled":true}]}`))
		case "/admin/llm/providers":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": desired.Providers})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	client := adminclient.New(adminclient.Config{BaseURL: srv.URL})
	var action string
	err = applyProviders(t.Context(), client, desired, func(_, _, a string, err error) { action = a })
	if err != nil || action != "skip" {
		t.Fatalf("reapply action=%s, err=%v", action, err)
	}
}
