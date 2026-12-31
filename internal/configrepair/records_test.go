package configrepair

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalTarget(t *testing.T) {
	for _, tc := range []struct{ policy, want string }{
		{`{"provider_id":" p "}`, "p"},
		{`{"type":"direct-provider","provider_id":" p "}`, "p"},
		{`{"type":"logical-model","provider_id":"p"}`, ""},
		{`{"provider_target":{"provider_id":" p "}}`, "p"},
		{`{"provider_id":" ","provider_target":{"provider_id":"p"}}`, "p"},
		{`{"provider_id":"p","provider_target":{"provider_id":" p "}}`, "p"},
		{`{"provider_id":"p","provider_target":{"provider_id":"q"}}`, ""},
		{`{"provider_id":" ","provider_target":{"provider_id":""}}`, ""},
		{`{"provider_id":42}`, ""},
		{`{"provider_target":null}`, ""},
		{`{"provider_id":null}`, ""},
		{`{"provider_target":{"provider_id":false}}`, ""},
		{`[]`, ""},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			data, err := CanonicalTarget([]byte(`{"id":"r","target_policy":` + tc.policy + `}`))
			if tc.want == "" {
				if err == nil {
					t.Fatal("accepted invalid target")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var r struct {
				Policy map[string]json.RawMessage `json:"target_policy"`
			}
			if err := json.Unmarshal(data, &r); err != nil {
				t.Fatal(err)
			}
			if _, ok := r.Policy["provider_id"]; ok {
				t.Fatal("outer provider retained")
			}
			var target struct {
				ID string `json:"provider_id"`
			}
			if err := json.Unmarshal(r.Policy["provider_target"], &target); err != nil {
				t.Fatal(err)
			}
			if target.ID != tc.want {
				t.Fatalf("provider changed: %s", data)
			}
		})
	}
}

func TestApplyDoesNotPartiallyConvertOrRemoveBudgets(t *testing.T) {
	records := []Record{
		{Family: "routes", ID: "a", Data: json.RawMessage(`{"id":"a","kind":"llm","match_policy":{"path_prefix":"/a"},"target_policy":{"provider_id":"p"}}`)},
		{Family: "routes", ID: "b", Data: json.RawMessage(`{"id":"b","kind":"llm","match_policy":{"path_prefix":"/b"},"target_policy":{"provider_id":"p","provider_target":{"provider_id":"q"}}}`)},
		{Family: "agents", ID: "agent", Data: json.RawMessage(`{"id":"agent","policy":{"budget":{}}}`)},
	}
	original, _ := json.Marshal(records)
	_, err := Apply(records, []Operation{{Family: "routes", ID: "a", Action: "convert-target", Data: json.RawMessage(`{"models":[{"name":"gpt-4.1","upstream_model":"gpt-4.1"}]}`)}, {Family: "routes", ID: "b", Action: "convert-target", Data: json.RawMessage(`{"models":[{"name":"gpt-4.1","upstream_model":"gpt-4.1"}]}`)}})
	if err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("error = %v", err)
	}
	after, _ := json.Marshal(records)
	if string(original) != string(after) {
		t.Fatal("failed batch mutated input")
	}
	_, err = Apply(records, []Operation{{Family: "routes", ID: "a", Action: "convert-target", Data: json.RawMessage(`{"models":[{"name":"gpt-4.1","upstream_model":"gpt-4.1"}]}`)}, {Family: "routes", ID: "b", Action: "delete"}})
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("budget silently removed: %v", err)
	}
	out, err := Apply(records, []Operation{{Family: "routes", ID: "a", Action: "convert-target", Data: json.RawMessage(`{"models":[{"name":"gpt-4.1","upstream_model":"gpt-4.1"}]}`)}, {Family: "routes", ID: "b", Action: "delete"}, {Family: "agents", ID: "agent", Action: "remove-budget"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(Inspect(out)) != 0 {
		t.Fatal("repair left hazards")
	}
}

func TestConvertTargetChecksExplicitModelOverrides(t *testing.T) {
	records := []Record{
		{Family: "routes", ID: "a", Data: json.RawMessage(`{"id":"a","kind":"llm","protocol":"openai","target_policy":{"provider_id":"p"}}`)},
		{Family: "provider_models", ID: recordKey([]string{"p", "m"}), Data: json.RawMessage(`{"provider_id":"p","upstream_model":"m","enabled":true,"capability_overrides":{"tools":true}}`)},
	}
	for _, tc := range []struct {
		name      string
		overrides string
		wantError string
	}{
		{"same overrides", `,"capability_overrides":{"tools":true}`, ""},
		{"conflicting overrides", `,"capability_overrides":{"tools":false}`, "conflicting capability_overrides"},
		{"misspelled override", `,"capability_overrides":{"tool":true}`, "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := json.RawMessage(`{"models":[{"name":"m","upstream_model":"m"` + tc.overrides + `}]}`)
			out, err := Apply(records, []Operation{{Family: "routes", ID: "a", Action: "convert-target", Data: data}})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || len(out) != 2 || string(out[1].Data) != string(records[1].Data) {
				t.Fatalf("existing policy changed: %v, %v", out, err)
			}
		})
	}
}

func TestInspectionAndExplicitRepair(t *testing.T) {
	for _, budget := range []string{`{}`, `{"max_turns_per_day":0}`, `false`} {
		r := Record{Family: "agents", ID: "a", Data: json.RawMessage(`{"id":"a","policy":{"budget":` + budget + `}}`)}
		if len(Inspect([]Record{r})) != 1 {
			t.Fatal("non-null budget not reported")
		}
	}
	records := []Record{
		{Family: "routes", ID: "a", Data: json.RawMessage(`{"id":"a","kind":"mcp","match_policy":{"path_prefix":"/a"}}`)},
		{Family: "routes", ID: "b", Data: json.RawMessage(`{"id":"b","kind":"agent","match_policy":{"path_prefix":"/a"},"disabled":true}`)},
	}
	if len(Inspect(records)) != 1 {
		t.Fatal("ambiguity not reported")
	}
	if _, err := Apply(records, nil); err == nil {
		t.Fatal("implicitly chose a route")
	}
	if _, err := Apply(records, []Operation{{Family: "routes", ID: "b", Action: "replace", Data: json.RawMessage(`{"id":"b","kind":"agent","match_policy":{"path_prefix":"/b"}}`)}}); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRejectsMissingLLMPolicy(t *testing.T) {
	for _, field := range []string{"", `,"target_policy":null`, `,"target_policy":{}`} {
		t.Run(field, func(t *testing.T) {
			records := []Record{{
				Family: "routes", ID: "r",
				Data: json.RawMessage(`{"id":"r","kind":"llm","protocol":"openai"` + field + `}`),
			}}
			if err := Validate(records); err == nil {
				t.Fatal("offline validation accepted a missing or empty LLM policy")
			}
		})
	}
}

func TestInspectNormalizesAgentProtocolForRouteConflicts(t *testing.T) {
	records := []Record{
		{
			Family: "routes",
			ID:     "native",
			Data: json.RawMessage(`{
				"id":"native","kind":"agent","protocol":" a2a ",
				"match_policy":{"host":"agent.example","path_prefix":"/agent","methods":["GET","POST"]},
				"target_policy":{"kind":"agent","agent_id":"remote"}
			}`),
		},
		{
			Family: "routes",
			ID:     "turn",
			Data: json.RawMessage(`{
				"id":"turn","kind":"agent","protocol":"at",
				"match_policy":{"host":"agent.example","path_prefix":"/agent","methods":["PUT"]},
				"target_policy":{"kind":"agent","agent_id":"builtin"}
			}`),
		},
	}
	issues := Inspect(records)
	if len(issues) != 1 || issues[0].Field != "match_policy" || !strings.Contains(issues[0].Action, `ambiguous routes "native" and "turn"`) {
		t.Fatalf("Inspect returned %v, want conflict between native and turn routes", issues)
	}
}

func TestOfflineRepairAcceptsStoredLegacyAgentProtocolOnly(t *testing.T) {
	legacy := json.RawMessage(`{"id":"ingress","Kind":"agent","Protocol":"\u00a0agent\t","match_policy":{"path_prefix":"/agent"},"target_policy":{"agent_id":"agent"}}`)
	records := []Record{
		{Family: "agents", ID: "agent", Data: json.RawMessage(`{"id":"agent","name":"Agent","disabled":true,"runtime":{"type":"http","http":{"card_url":"https://example.org/card","protocol":"a2a"}}}`)},
		{Family: "routes", ID: "ingress", Data: legacy},
	}
	if err := Validate(records); err != nil {
		t.Fatalf("stored legacy AgentRoute should migrate on registration: %v", err)
	}
	op := Operation{Family: "routes", ID: "ingress", Action: "replace", Data: legacy}
	if _, err := Apply(records, []Operation{op}); err == nil || !strings.Contains(err.Error(), "protocol must be") {
		t.Fatalf("replacement with legacy Agent protocol: %v", err)
	}
	op.Data = json.RawMessage(strings.Replace(string(legacy), `"Protocol":"\u00a0agent\t"`, `"protocol":"at"`, 1))
	repaired, err := Apply(records, []Operation{op})
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(repaired); err != nil {
		t.Fatalf("canonical replacement failed validation: %v", err)
	}
}

func TestRepairBuiltinUnsupportedWorkflowMiddleware(t *testing.T) {
	bad := `{"id":"a","name":"agent","routes":{"llm_route_ids":["r"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},"middlewares":{"plantask":{"enabled":true}},"topology":{"kind":"loop","sub_agents":[{"name":"child"}]}}}}`
	records := []Record{
		{Family: "agents", ID: "a", Data: json.RawMessage(bad)},
		{Family: "providers", ID: "p", Data: json.RawMessage(`{"id":"p","provider_type":"openai"}`)},
		{Family: "routes", ID: "r", Data: json.RawMessage(`{"id":"r","kind":"llm","protocol":"openai","match_policy":{"path_prefix":"/llm"},"target_policy":{"type":"models","default_model":"chat","model_targets":[{"kind":"provider-model","provider_id":"p","upstream_model":"chat"}]}}`)},
	}
	if issues := Inspect(records); len(issues) != 1 || !strings.Contains(issues[0].Action, "middlewares") {
		t.Fatalf("issues: %+v", issues)
	}
	fixed := strings.Replace(bad, `"enabled":true`, `"enabled":false`, 1)
	repaired, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: json.RawMessage(fixed)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(repaired); err != nil {
		t.Fatal(err)
	}
}

func TestInspectRepeatedBuiltinEnvelopes(t *testing.T) {
	for _, raw := range []string{
		`{"id":"a","name":"a","routes":{"llm_route_ids":["r"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},"permissions":{"mode":"interactive"}},"Builtin":{"model":{"llm_route_id":"r"}}}}`,
		`{"id":"a","name":"a","runtime":{"type":"builtin","builtin":{}},"Runtime":{"type":"http"}}`,
	} {
		records := []Record{{Family: "agents", ID: "a", Data: json.RawMessage(raw)}}
		if issues := Inspect(records); len(issues) != 1 || issues[0].Field != "record" {
			t.Fatalf("issues: %+v", issues)
		}
		fixed := json.RawMessage(`{"id":"a","name":"a","runtime":{"type":"http","http":{"card_url":"https://example.com/card","protocol":"a2a"}}}`)
		repaired, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: fixed}})
		if err != nil {
			t.Fatal(err)
		}
		if err := Validate(repaired); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInspectBuiltinDecodeFailures(t *testing.T) {
	for _, raw := range []string{
		`{"id":"a","name":"a","routes":{"llm_route_ids":["r"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"}}},"unknown_private_field":"token"}`,
		`{"id":"a","name":"a","runtime":{"type":"builtin","builtin":{"permissions":{"mod":"interactive"}}}}`,
		`{"id":"a","name":"a","routes":{"llm_route_ids":["r"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},"permissions":{"mode":"interactive","MODE":"auto_approve"}}}}`,
		`{"id":"a","name":"a","runtime":{"builtin":{"tools":[{"unknown_private_field":"token"}]},"type":"builtin"}}`,
		`{"id":"a","name":"a","runtime":{"type":"builtin","builtin":{"limits":{"turn_timeout_seconds":"token"}}}}`,
		`{"id":"a","name":"a","runtime":{"type":" builtin ","builtin":{}}}`,
	} {
		records := []Record{{Family: "agents", ID: "a", Data: json.RawMessage(raw)}}
		issues := Inspect(records)
		if len(issues) != 1 || issues[0].Field != "runtime.builtin" || strings.Contains(issues[0].Action, "token") || strings.Contains(issues[0].Action, "unknown_private_field") {
			t.Errorf("issues: %+v", issues)
		}
		if _, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: json.RawMessage(raw)}}); err == nil {
			t.Error("accepted invalid builtin replacement")
		}
	}
}

func TestRepairBuiltinPermissionMode(t *testing.T) {
	bad := `{"id":"a","name":"a","routes":{"llm_route_ids":["r"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},"permissions":{"mod":"interactive"}}}}`
	records := []Record{{Family: "agents", ID: "a", Data: json.RawMessage(bad)}}
	fixed := strings.Replace(bad, `"mod"`, `"mode"`, 1)
	if _, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: json.RawMessage(fixed)}}); err != nil {
		t.Fatal(err)
	}
}

func TestRepairBuiltinBlankToolName(t *testing.T) {
	bad := `{"id":"a","name":"a","routes":{"llm_route_ids":["r"]},"resources":{"connector_ids":["docs"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},"tools":[{"connector_id":"docs","tools":[" "]}]}}}`
	records := []Record{{Family: "agents", ID: "a", Data: json.RawMessage(bad)}}
	if issues := Inspect(records); len(issues) != 1 || !strings.Contains(issues[0].Action, "tool names") {
		t.Fatalf("issues: %+v", issues)
	}
	fixed := strings.Replace(bad, `[" "]`, `["read"]`, 1)
	if _, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: json.RawMessage(fixed)}}); err != nil {
		t.Fatal(err)
	}
}

func TestRepairBuiltinIncompleteModelOverride(t *testing.T) {
	bad := `{"id":"a","name":"a","routes":{"llm_route_ids":["r"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},"topology":{"kind":"supervisor","sub_agents":[{"name":"child","model":{"model":"other"}}]}}}}`
	records := []Record{{Family: "agents", ID: "a", Data: json.RawMessage(bad)}}
	if issues := Inspect(records); len(issues) != 1 || !strings.Contains(issues[0].Action, "llm_route_id") {
		t.Fatalf("issues: %+v", issues)
	}
	fixed := strings.Replace(bad, `"model":"other"`, `"model":"other","llm_route_id":"r"`, 1)
	if _, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: json.RawMessage(fixed)}}); err != nil {
		t.Fatal(err)
	}
}

func TestRepairBuiltinTimeoutOverflow(t *testing.T) {
	for _, policy := range []string{
		`"limits":{"turn_timeout_seconds":9223372037}`,
		`"permissions":{"mode":"interactive","timeout_seconds":9223372037}`,
	} {
		raw := `{"id":"a","name":"a","routes":{"llm_route_ids":["r"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},` + policy + `}}}`
		records := []Record{{Family: "agents", ID: "a", Data: json.RawMessage(raw)}}
		if issues := Inspect(records); len(issues) != 1 || issues[0].Field != "runtime.builtin" {
			t.Fatalf("undetected timeout overflow in %s: %+v", policy, issues)
		}
		fixed := strings.Replace(raw, "9223372037", "600", 1)
		if _, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: json.RawMessage(fixed)}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMixedCaseACPRequiresExplicitLauncherChoice(t *testing.T) {
	for _, field := range []string{"Launcher", "Agent_Type"} {
		records := []Record{
			{Family: "acp_launchers", ID: "codex", Data: json.RawMessage(`{"id":"codex","command":"/opt/adapter"}`)},
			{Family: "agents", ID: "writer", Data: json.RawMessage(`{"id":"writer","name":"Writer","Runtime":{"Type":"acp","ACP":{"` + field + `":"codex","cwd":"/workspace"}}}`)},
		}
		_, err := Apply(records, []Operation{{Family: "acp_launchers", ID: "codex", Action: "delete"}})
		if err == nil || !strings.Contains(err.Error(), "still references ACP launcher override") {
			t.Errorf("%s: deletion without Agent choice returned %v", field, err)
		}
	}
}

func TestInspectACPDecodeAndValidationFailures(t *testing.T) {
	for _, raw := range []string{
		`{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace","unknown_private_field":"token"}}}`,
		`{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace","args":"token"}}}`,
		`{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"relative/path"}}}`,
		`{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace","permission_mode":"invalid"}}}`,
		`{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/private/token","allowed_roots":["/workspace"]}}}`,
		`{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace"}},"resources":{"unknown_private_field":"token"}}`,
		`{"id":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace"}}}`,
	} {
		records := []Record{{Family: "agents", ID: "a", Data: json.RawMessage(raw)}}
		issues := Inspect(records)
		if len(issues) != 1 || issues[0].Field != "runtime.acp" || strings.Contains(issues[0].Action, "token") || strings.Contains(issues[0].Action, "unknown_private_field") {
			t.Errorf("issues for %s: %+v", raw, issues)
		}
		if _, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: json.RawMessage(raw)}}); err == nil {
			t.Errorf("accepted invalid ACP replacement %s", raw)
		}
	}
}

func TestInspectRejectsAmbiguousAgentPolicyAndInvalidHTTPRuntime(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		field string
	}{
		{
			raw:   `{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace"}},"policy":{"budget":{"max_turns_per_day":10},"Budget":null}}`,
			field: "policy",
		},
		{
			raw:   `{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace"}},"policy":{"max_agent_depth":1,"Max_Agent_Depth":9}}`,
			field: "policy",
		},
		{
			raw:   `{"id":"a","name":"a","runtime":{"type":"http","http":{"card_url":"https://secret.internal/card","Card_URL":"https://other.internal/card","protocol":"a2a"}}}`,
			field: "runtime.http",
		},
		{
			raw:   `{"id":"a","name":"a","runtime":{"type":"http","http":{"card_url":"http://secret.internal/card","protocol":"a2a"}}}`,
			field: "runtime.http",
		},
	} {
		records := []Record{{Family: "agents", ID: "a", Data: json.RawMessage(tc.raw)}}
		issues := Inspect(records)
		if len(issues) != 1 || issues[0].Field != tc.field || strings.Contains(issues[0].Action, "secret.internal") {
			t.Errorf("issues for %s: %+v", tc.raw, issues)
		}
		if _, err := Apply(records, []Operation{{Family: "agents", ID: "a", Action: "replace", Data: json.RawMessage(tc.raw)}}); err == nil {
			t.Errorf("accepted invalid replacement %s", tc.raw)
		}
	}
	ambiguousBudget := json.RawMessage(`{"id":"a","name":"a","runtime":{"type":"acp","acp":{"launcher":"opencode","cwd":"/workspace"}},"policy":{"budget":{"max_turns_per_day":10},"Budget":null}}`)
	if _, err := removeAgentBudget(ambiguousBudget); err == nil {
		t.Fatal("removeAgentBudget accepted ambiguous policy")
	}
}
