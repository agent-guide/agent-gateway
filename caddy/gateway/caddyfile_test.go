package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	configstoresqlite "github.com/agent-guide/agent-gateway/caddy/configstore/sqlite"
	llmroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
)

func TestParseAppFromCaddyfile(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		provider local-ollama {
			provider_type ollama
			base_url http://127.0.0.1:11434/v1
			default_model qwen2.5
		}

		config_store sqlite {
			path /tmp/agent-gateway.db
		}
		credential_refresh_command /opt/agw-auth refresh --profile oauth

		metrics {
			retention_days 14
			max_agent_depth 3
			otlp {
				endpoint 127.0.0.1:4317
				protocol grpc
				insecure
				components
				header X-Auth-Token secret
				service_name my-gateway
				timeout_seconds 5
			}
		}

		route openai-chat {
			protocol openai
			host api.example.test
			path_prefix /tenant-a
			method POST
			require_virtual_key
			target model local-ollama gpt-4.1
		}
	}
	`)

	val, err := parseApp(d, nil)
	if err != nil {
		t.Fatalf("parseApp() error = %v", err)
	}

	appVal, ok := val.(httpcaddyfile.App)
	if !ok {
		t.Fatalf("parseApp() type = %T, want httpcaddyfile.App", val)
	}
	if appVal.Name != "agent_gateway" {
		t.Fatalf("app name = %q, want agent_gateway", appVal.Name)
	}

	var app App
	if err := json.Unmarshal(appVal.Value, &app); err != nil {
		t.Fatalf("unmarshal app json: %v", err)
	}

	if len(app.ConfigStoreRaw) != 1 {
		t.Fatalf("config_store count = %d, want 1", len(app.ConfigStoreRaw))
	}
	if app.CredentialRefreshCommand != "/opt/agw-auth" {
		t.Fatalf("credential_refresh_command = %q, want /opt/agw-auth", app.CredentialRefreshCommand)
	}
	if got, want := strings.Join(app.CredentialRefreshArgs, " "), "refresh --profile oauth"; got != want {
		t.Fatalf("credential_refresh_args = %q, want %q", got, want)
	}
	if len(app.Providers) != 1 {
		t.Fatalf("provider count = %d, want 1", len(app.Providers))
	}

	ollama := app.Providers["local-ollama"]
	if ollama.Id != "local-ollama" {
		t.Fatalf("ollama id = %q, want local-ollama", ollama.Id)
	}
	if ollama.ProviderType != "ollama" {
		t.Fatalf("ollama provider_type = %q, want ollama", ollama.ProviderType)
	}
	if ollama.BaseURL != "http://127.0.0.1:11434/v1" {
		t.Fatalf("ollama base_url = %q", ollama.BaseURL)
	}
	if ollama.DefaultModel != "qwen2.5" {
		t.Fatalf("ollama default_model = %q", ollama.DefaultModel)
	}

	var cfg configstoresqlite.SQLiteConfigStoreBackend
	if err := json.Unmarshal(app.ConfigStoreRaw["sqlite"], &cfg); err != nil {
		t.Fatalf("unmarshal sqlite config store: %v", err)
	}
	if cfg.SQLitePath != "/tmp/agent-gateway.db" {
		t.Fatalf("sqlite path = %q, want /tmp/agent-gateway.db", cfg.SQLitePath)
	}
	if app.Metrics.RetentionDays != 14 || app.Metrics.MaxAgentDepth != 3 {
		t.Fatalf("metrics = %+v, want retention_days=14 max_agent_depth=3", app.Metrics)
	}
	otlp := app.Metrics.OTLP
	if otlp.Endpoint != "127.0.0.1:4317" || otlp.Protocol != "grpc" || !otlp.Insecure {
		t.Fatalf("otlp = %+v, want endpoint=127.0.0.1:4317 protocol=grpc insecure", otlp)
	}
	if otlp.Headers["X-Auth-Token"] != "secret" || otlp.ServiceName != "my-gateway" || otlp.TimeoutSeconds != 5 {
		t.Fatalf("otlp = %+v, want header X-Auth-Token=secret service_name=my-gateway timeout_seconds=5", otlp)
	}
	if !otlp.Components {
		t.Fatalf("otlp = %+v, want components enabled", otlp)
	}
	if len(app.LLMRoutes) != 1 {
		t.Fatalf("llm route count = %d, want 1", len(app.LLMRoutes))
	}
	routeCfg := app.LLMRoutes[0]
	if routeCfg.ID != "openai-chat" {
		t.Fatalf("route id = %q, want openai-chat", routeCfg.ID)
	}
	if routeCfg.Kind != routecore.RouteKindLLM {
		t.Fatalf("route kind = %q, want llm", routeCfg.Kind)
	}
	if routeCfg.Protocol != llmroutepkg.RouteProtocolOpenAI {
		t.Fatalf("route protocol = %q, want openai", routeCfg.Protocol)
	}
	if routeCfg.MatchPolicy.Host != "api.example.test" || routeCfg.MatchPolicy.PathPrefix != "/tenant-a" {
		t.Fatalf("route match = %#v", routeCfg.MatchPolicy)
	}
	if len(routeCfg.MatchPolicy.Methods) != 1 || routeCfg.MatchPolicy.Methods[0] != "POST" {
		t.Fatalf("route methods = %#v", routeCfg.MatchPolicy.Methods)
	}
	if !routeCfg.AuthPolicy.RequireVirtualKey {
		t.Fatal("expected route require_virtual_key to be true")
	}
	route, err := llmroutepkg.NewLLMRouteFromConfig(routeCfg)
	if err != nil {
		t.Fatalf("NewLLMRouteFromConfig() error = %v", err)
	}
	directPolicy := route.TargetPolicy
	if directPolicy == nil || directPolicy.ModelTargets[0].ProviderID != "local-ollama" {
		t.Fatalf("route target_policy = %#v", route.TargetPolicy)
	}

}

func TestParseAppProviderTypesBlockDoesNotBreakFollowingDirectives(t *testing.T) {
	// Regression: parsing the provider_types block must not disturb the shared
	// dispenser's block bookkeeping, otherwise the next provider/route directive
	// fails to parse.
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		config_store sqlite {
			path /tmp/agent-gateway.db
		}

		provider_types {
			zhipu
		}

		provider zhipu-test {
			provider_type zhipu
			default_model glm-4.7
		}

		route code-test {
			protocol anthropic
			path_prefix /codetest
			require_virtual_key false
			target model zhipu-test gpt-4.1
		}
	}
	`)

	val, err := parseApp(d, nil)
	if err != nil {
		t.Fatalf("parseApp() error = %v", err)
	}

	var app App
	if err := json.Unmarshal(val.(httpcaddyfile.App).Value, &app); err != nil {
		t.Fatalf("unmarshal app json: %v", err)
	}
	if len(app.ProviderTypes) != 1 || app.ProviderTypes[0].ProviderType != "zhipu" {
		t.Fatalf("provider_types = %#v, want one zhipu entry", app.ProviderTypes)
	}
	if _, ok := app.Providers["zhipu-test"]; !ok {
		t.Fatalf("provider zhipu-test missing; providers = %#v", app.Providers)
	}
	if len(app.LLMRoutes) != 1 || app.LLMRoutes[0].ID != "code-test" {
		t.Fatalf("routes = %#v, want one code-test route", app.LLMRoutes)
	}
}

func TestParseAppRejectsUnknownConfigStore(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		config_store memory
	}
	`)

	if _, err := parseApp(d, nil); err == nil {
		t.Fatal("expected unsupported config_store type to fail")
	}
}

func TestParseAppRejectsAuthenticatorDirective(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		authenticator codex
	}
	`)

	if _, err := parseApp(d, nil); err == nil {
		t.Fatal("expected authenticator directive to fail")
	}
}

func TestParseAppRejectsDuplicateRouteID(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		route openai-chat {
			target model ollama gpt-4.1
		}
		route openai-chat {
			target model openai gpt-4.1
		}
	}
	`)

	if _, err := parseApp(d, nil); err == nil {
		t.Fatal("expected duplicate route to fail")
	}
}

func TestParseAppRejectsLogicalModelDirective(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		logical_model chat-fast {
			bind openai-main gpt-4.1-mini
		}
	}
	`)

	if _, err := parseApp(d, nil); err == nil {
		t.Fatal("expected logical_model directive to fail")
	}
}

func TestParseAppRejectsTargetModel(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		route openai-chat {
			protocol openai
			target model chat-fast openai-main gpt-4.1-mini weight 100 default
		}
	}
	`)

	_, err := parseApp(d, nil)
	if err == nil {
		t.Fatal("expected target model to fail")
	}
	if !strings.Contains(err.Error(), "target requires model") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseAppRejectsLogicalTargetPolicy(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		route openai-chat {
			protocol openai
			target_policy logical-model {
				model chat-fast openai-main gpt-4.1-mini
			}
		}
	}
	`)

	_, err := parseApp(d, nil)
	if err == nil {
		t.Fatal("expected logical-model target_policy to fail")
	}
	if !strings.Contains(err.Error(), "only target_policy models is supported") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseAppRejectsVirtualKeyDirective(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
	agent_gateway {
		virtualkey key1 {}
	}
	`)

	_, err := parseApp(d, nil)
	if err == nil {
		t.Fatal("expected virtualkey directive to fail")
	}
	if !strings.Contains(err.Error(), "virtualkey is no longer supported in the Caddyfile") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCaddyfileRejectsExtensionConfiguration(t *testing.T) {
	d := caddyfile.NewTestDispenser("agent_gateway {\n extension example.fixture.secret 1 /does/not/exist.json\n}")
	_, err := parseApp(d, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown subdirective: extension") {
		t.Fatalf("expected extension rejection, got %v", err)
	}
}

func TestParseHTTPConnectorHostSettings(t *testing.T) {
	d := caddyfile.NewTestDispenser(`agent_gateway {
 connector_egress {
  mode public_only
  allow_origin http://orders.internal:8080
 }
 metrics {
  otlp {
   endpoint localhost:4317
   http_client_spans
  }
 }
}`)
	value, err := parseApp(d, nil)
	if err != nil {
		t.Fatal(err)
	}
	var app App
	if err := json.Unmarshal(value.(httpcaddyfile.App).Value, &app); err != nil {
		t.Fatal(err)
	}
	if app.ConnectorEgress.Mode != "public_only" || len(app.ConnectorEgress.AllowOrigins) != 1 || app.ConnectorEgress.AllowOrigins[0] != "http://orders.internal:8080" || !app.Metrics.OTLP.HTTPClientSpans {
		t.Fatal("HTTP connector settings lost")
	}
}

func TestParseIndependentModelResources(t *testing.T) {
	d := caddyfile.NewTestDispenser(`agent_gateway {
 provider_model p upstream {
  streaming true
  tools true
 }
 logical_model shared {
  strategy priority
  candidate p upstream {
   priority 10
   capability_overrides {
    vision true
    tools false
    context_window 123
   }
  }
  fallback {
   enabled true
   max_num 1
  }
 }
 route chat {
  protocol openai
  path_prefix /chat
  target logical chat shared
  default_model chat
 }
 }`)
	value, err := parseApp(d, nil)
	if err != nil {
		t.Fatal(err)
	}
	var app App
	if err := json.Unmarshal(value.(httpcaddyfile.App).Value, &app); err != nil {
		t.Fatal(err)
	}
	if len(app.ProviderModels) != 1 || len(app.LogicalModels) != 1 || len(app.LLMRoutes) != 1 {
		t.Fatalf("missing model declarations: %+v", app)
	}
	if !app.ProviderModels[0].Enabled || !app.ProviderModels[0].CapabilityOverrides.Tools || app.LogicalModels[0].Fallback.MaxNum != 1 {
		t.Fatalf("model metadata lost: %+v", app)
	}
	caps := app.LogicalModels[0].Candidates[0].CapabilityOverrides.Apply(provider.ModelCapabilities{Streaming: true, Tools: true})
	if !caps.Streaming || !caps.Vision || caps.Tools || caps.ContextWindow != 123 {
		t.Fatalf("candidate capability overrides lost: %+v", caps)
	}
	route, err := llmroutepkg.NewLLMRouteFromConfig(app.LLMRoutes[0])
	if err != nil {
		t.Fatal(err)
	}
	policy := route.TargetPolicy
	if policy.DefaultModel != "chat" || len(policy.ModelTargets) != 1 || policy.ModelTargets[0].LogicalModelID != "shared" {
		t.Fatalf("wrong targets: %+v", policy)
	}
}

func TestParseQuotedModelResourceArguments(t *testing.T) {
	d := caddyfile.NewTestDispenser(`agent_gateway {
 provider_model "p" "upstream" {
  enabled "true"
  streaming "true"
  tools "false"
  context_window "1000"
  max_output_tokens "100"
  credential_scope "custom"
 }
 logical_model "shared" {
  strategy "priority"
  disabled "false"
  candidate "p" "upstream" {
   priority "10"
   weight "2"
  }
  fallback {
   enabled "true"
   max_num "1"
  }
 }
 route chat {
  protocol openai
  path_prefix /chat
  target_policy "models" {
   target logical "chat" "shared"
   default_model "chat"
   credential_selector "round_robin"
   credential_scope_order "model_custom" "provider_id"
   credential_type_order "api_key" "oauth_token"
  }
 }
}`)
	value, err := parseApp(d, nil)
	if err != nil {
		t.Fatal(err)
	}
	var app App
	if err := json.Unmarshal(value.(httpcaddyfile.App).Value, &app); err != nil {
		t.Fatal(err)
	}
	m, l := app.ProviderModels[0], app.LogicalModels[0]
	if m.ProviderID != "p" || m.UpstreamModel != "upstream" || !m.Enabled || m.CredentialScope != "custom" || m.CapabilityOverrides.ContextWindow != 1000 || m.CapabilityOverrides.MaxOutputTokens != 100 || !m.CapabilityOverrides.Streaming {
		t.Fatalf("incorrect ProviderModel: %+v", m)
	}
	if l.Candidates[0].ProviderID != m.ProviderID || l.Candidates[0].UpstreamModel != m.UpstreamModel || l.Candidates[0].Priority != 10 || l.Candidates[0].Weight != 2 || !l.Fallback.Enabled || l.Fallback.MaxNum != 1 {
		t.Fatalf("incorrect LogicalModel: %+v", l)
	}
	r, err := llmroutepkg.NewLLMRouteFromConfig(app.LLMRoutes[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ValidateDefinition(); err != nil {
		t.Fatal(err)
	}
}

func TestParseProviderModelRouteConstraints(t *testing.T) {
	for _, tc := range []struct {
		name, targets string
		valid         bool
	}{
		{"one provider", "target model p a\n target model p b", true},
		{"two providers", "target model p a\n target model q b", false},
		{"mixed kinds", "target model p a\n target logical chat shared", false},
		{"removed alias syntax", "target model chat p a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := caddyfile.NewTestDispenser("agent_gateway {\n route chat {\n protocol openai\n " + tc.targets + "\n }\n}")
			_, err := parseApp(d, nil)
			if (err == nil) != tc.valid {
				t.Fatalf("parseApp error=%v valid=%v", err, tc.valid)
			}
		})
	}
}

func TestConnectorEgressRejectsInvalidConfiguration(t *testing.T) {
	for _, block := range []string{
		"http_api_policy_file /does/not/exist",
		"connector_egress {\n mode deny\n}",
		"connector_egress {\n allow_origin https://example.com/path\n}",
		"connector_egress {\n allow_origin https://example.com\n allow_origin https://EXAMPLE.com:443\n}",
		"connector_egress {\n unexpected value\n}",
		"connector_egress {\n mode public_only\n mode unrestricted\n}",
	} {
		if _, err := parseApp(caddyfile.NewTestDispenser("agent_gateway {\n"+block+"\n}"), nil); err == nil {
			t.Fatalf("invalid block accepted: %s", block)
		}
	}
	var app App
	if err := json.Unmarshal([]byte(`{"http_api_policy_file":"/does/not/exist"}`), &app); err == nil {
		t.Fatal("legacy JSON option accepted")
	}
}

func TestRejectLegacyACPLaunchersFile(t *testing.T) {
	d := caddyfile.NewTestDispenser(`agent_gateway {
 acp_launchers_file "/etc/agent gateway/acp-launchers.json"
}`)
	if _, err := parseApp(d, nil); err == nil {
		t.Fatal("legacy Caddyfile directive accepted")
	}
	var app App
	if err := json.Unmarshal([]byte(`{"acp_launchers_file":"/legacy.json"}`), &app); err == nil {
		t.Fatal("legacy Caddy JSON key accepted")
	}
}
