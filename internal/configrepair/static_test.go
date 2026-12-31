package configrepair

import (
	"encoding/json"
	"testing"
)

func TestStaticRepairPreservesProviderNumbers(t *testing.T) {
	const options = `{"count":9007199254740993,"fraction":0.123456789012345678901,"values":[2.00,1e03]}`
	for _, tc := range []struct {
		name  string
		caddy bool
		input string
	}{
		{"bundle", false, "apiVersion: gateway.agw/v1alpha1\nkind: GatewayBundle\nproviders:\n  - id: p\n    options: " + options + "\n"},
		{"caddy", true, `{"other":1e400,"apps":{"agent_gateway":{"providers":{"p":{"options":` + options + `}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := DecodeStatic([]byte(tc.input), tc.caddy)
			if err != nil {
				t.Fatal(err)
			}
			records, err := doc.Records()
			if err != nil {
				t.Fatal(err)
			}
			data, err := doc.Encode(records)
			if err != nil {
				t.Fatal(err)
			}
			if tc.caddy {
				var root struct{ Other json.RawMessage }
				if err := json.Unmarshal(data, &root); err != nil || string(root.Other) != "1e400" {
					t.Fatalf("unrelated Caddy number changed to %s, err=%v", root.Other, err)
				}
			}
			reloaded, err := DecodeStatic(data, tc.caddy)
			if err != nil {
				t.Fatal(err)
			}
			records, err = reloaded.Records()
			if err != nil || len(records) != 1 {
				t.Fatalf("got %d records after repair, err=%v", len(records), err)
			}
			var provider struct{ Options json.RawMessage }
			if err := json.Unmarshal(records[0].Data, &provider); err != nil {
				t.Fatal(err)
			}
			if string(provider.Options) != options {
				t.Fatalf("repair changed numeric options to %s", provider.Options)
			}
		})
	}
}

func TestStaticInspectionRejectsAmbiguousConfiguration(t *testing.T) {
	for _, tc := range []struct {
		caddy bool
		data  string
	}{
		{false, "apiVersion: gateway.agw/v1alpha1\nkind: GatewayBundle\nvirtualKeys: []\nVirtualKeys: []"},
		{true, `{"apps":{"agent_gateway":{}},"Apps":{"agent_gateway":{"acp":{"max_total_instances":99}}}}`},
		{true, `{"Apps":{"agent_gateway":{"acp":{"default_max_instances":-1}}}}`},
		{true, `{"apps":{"agent_gateway":{"acp":{},"ACP":{}}}}`},
		{true, `{"apps":{"agent_gateway":{"ACP":{"max_total_instances":1,"Max_Total_Instances":2}}}}`},
		{true, `{"apps":{"agent_gateway":{"acp":{"default_max_instances":-1}}}}`},
		{true, `{"apps":{"agent_gateway":{"acp":{"default_idle_ttl":"-30s"}}}}`},
		{true, `{"apps":{"agent_gateway":{"acp":{"unknown":1}}}}`},
	} {
		if _, err := DecodeStatic([]byte(tc.data), tc.caddy); err == nil {
			t.Errorf("accepted invalid static config %s", tc.data)
		}
	}
}

func TestStaticInspectionSeesMixedCaseFamilies(t *testing.T) {
	doc, err := DecodeStatic([]byte("apiVersion: gateway.agw/v1alpha1\nkind: GatewayBundle\nAgents: [{ID: a, Runtime: {Type: acp, ACP: {Launcher: codex, cwd: /workspace}}}]\nMCPRoutes: [{ID: m, Connector_ID: c, Match_Policy: {path_prefix: /mcp}}]"), false)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := doc.Records()
	if err != nil || len(rows) != 2 || rows[0].Family != "routes" || rows[0].ID != "m" || rows[1].Family != "agents" || rows[1].ID != "a" {
		t.Fatalf("mixed-case family lost: %v, %v", rows, err)
	}
	badID, err := DecodeStatic([]byte("apiVersion: gateway.agw/v1alpha1\nkind: GatewayBundle\nagents: [{id: a, ID: b}]"), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badID.Records(); err == nil {
		t.Fatal("accepted duplicate mixed-case record IDs")
	}
	badProvider, err := DecodeStatic([]byte(`{"apps":{"agent_gateway":{"providers":{"p":{"ID":"other","provider_type":"openai"}}}}}`), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badProvider.Records(); err == nil {
		t.Fatal("accepted mismatched mixed-case static provider ID")
	}
}

func TestStaticProviderModelMixedCaseEnabled(t *testing.T) {
	const input = `apiVersion: gateway.agw/v1alpha1
kind: GatewayBundle
providers: [{id: p, provider_type: openai}]
ProviderModels: [{Provider_ID: p, Upstream_Model: m, Enabled: true}]
`
	for _, tc := range []struct {
		name, input string
		caddy       bool
	}{
		{"bundle", input, false},
		{"caddy", `{"apps":{"agent_gateway":{"providers":{"p":{"provider_type":"openai"}},"Provider_Models":[{"Provider_ID":"p","Upstream_Model":"m","Enabled":true}]}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := DecodeStatic([]byte(tc.input), tc.caddy)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := doc.Records()
			if err != nil || len(rows) != 2 || rows[1].ID != `["p","m"]` {
				t.Fatalf("records=%v, err=%v", rows, err)
			}
			if err := Validate(rows); err != nil {
				t.Fatal(err)
			}
			var model map[string]any
			if err := json.Unmarshal(rows[1].Data, &model); err != nil || model["enabled"] != true {
				t.Fatalf("model=%v, err=%v", model, err)
			}
		})
	}
}

func TestStaticCaddyProviderRegistration(t *testing.T) {
	for _, tc := range []struct {
		providers string
		valid     bool
	}{
		{`[]`, false},
		{`{"p":{"ID":42}}`, false},
		{`{"p":{"id":" "}}`, false},
		{`{"p":{"id":"p","ID":"p"}}`, false},
		{`{"p":{}}`, true},
		{`{"p":{"id":null}}`, true},
		{`{"p":{"ID":""}}`, true},
		{`{"p":{"Id":"p","options":{"KEY":1,"key":2}}}`, true},
	} {
		t.Run(tc.providers, func(t *testing.T) {
			doc, err := DecodeStatic([]byte(`{"apps":{"agent_gateway":{"providers":`+tc.providers+`}}}`), true)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := doc.Records()
			if !tc.valid {
				if err == nil {
					t.Fatalf("accepted invalid providers: %s", tc.providers)
				}
				return
			}
			if err != nil || len(rows) != 1 || rows[0].ID != "p" || len(Inspect(rows)) != 0 {
				t.Fatalf("records=%v, err=%v", rows, err)
			}
		})
	}
}

func TestStaticRepairClearsLastMixedCaseRouteAndPreservesACP(t *testing.T) {
	const data = `{"apps":{"agent_gateway":{"ACP":{"Default_Idle_TTL":"1d"},"LLM_Routes":[{"id":"r"}],"providers":{"p":{"options":{"KEY":1,"key":2}}}}}}`
	doc, err := DecodeStatic([]byte(data), true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := doc.Records()
	if err != nil || len(rows) != 2 {
		t.Fatalf("records=%v, err=%v", rows, err)
	}
	encoded, err := doc.Encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := DecodeStatic(encoded, true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = reloaded.Records()
	if err != nil || len(rows) != 1 || rows[0].Family != "providers" ||
		reloaded.app["acp"].(map[string]any)["Default_Idle_TTL"] != "1d" {
		t.Fatalf("unexpected static repair %s, err=%v", encoded, err)
	}
}
