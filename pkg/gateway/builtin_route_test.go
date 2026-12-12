package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/pkg/agent"
	b "github.com/agent-guide/agent-gateway/pkg/agent/builtin"
	"github.com/agent-guide/agent-gateway/pkg/gateway/modelcatalog"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

func TestBuiltinLiveRoute(t *testing.T)       { exerciseLiveRoute(t, false) }
func TestBuiltinParallelGateway(t *testing.T) { exerciseLiveRoute(t, true) }
func exerciseLiveRoute(t *testing.T, concurrent bool) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"gpt-4.1"}]}`)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"id":"test","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)
	g, _, _ := controlPlaneGateway(t)
	routing := g.modelRouting()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(g.ProviderManager().CreateConfig(ctx, provider.ProviderConfig{Id: "p", ProviderType: "openai", BaseURL: upstream.URL + "/v1"}))
	must(g.ModelCatalog().CreateProviderModel(ctx, modelcatalog.ProviderModel{ProviderID: "p", UpstreamModel: "gpt-4.1", Enabled: true, CapabilityOverrides: &provider.ModelCapabilities{Streaming: true, Tools: true}}))
	must(g.RouteConfigManager().Create(ctx, providerRoute("r", "p"), ""))
	a := agent.Agent{ID: "agt", Name: "agt", Runtime: agent.Runtime{Type: "builtin", Builtin: &agent.BuiltinRuntime{Model: agent.BuiltinModel{LLMRouteID: "r", Model: "gpt-4.1"}}}, Routes: agent.Routes{LLMRouteIDs: []string{"r"}}}
	must(g.AgentManager().Create(ctx, a))
	host := g.BuiltinHost()
	run := func() error {
		return host.ServeTurn(ctx, a.ID, b.TurnRequest{Input: "hello"}, func(ev b.TurnEvent) error { return nil })
	}
	must(run())
	if concurrent {
		for range 3 {
			done := make(chan error, 4)
			start := make(chan struct{})
			for range 4 {
				go func() { <-start; done <- run() }()
			}
			close(start)
			for range 4 {
				must(<-done)
			}
		}
		return
	}
	cfg, err := g.RouteConfigManager().Get(ctx, "r")
	must(err)
	generation, err := routing.RouteVersion(ctx, []string{"r"})
	must(err)
	cfg.Disabled = true
	must(g.RouteConfigManager().Update(ctx, "r", cfg))
	disabled, err := routing.RouteVersion(ctx, []string{"r"})
	must(err)
	if disabled == generation {
		t.Fatal("route generation unchanged")
	}
	_, err = g.LLMRouteResolver().ResolveByID(ctx, "r")
	if err == nil {
		t.Fatal("disabled route still resolves")
	}
	if err := run(); err == nil || calls.Load() != 1 {
		t.Fatalf("disabled route reached upstream: err=%v calls=%d", err, calls.Load())
	}
	cfg.Disabled = false
	must(g.RouteConfigManager().Update(ctx, "r", cfg))
	must(run())
	if calls.Load() != 2 {
		t.Fatalf("calls after re-enabling: %d", calls.Load())
	}
	cfg.TargetPolicy = []byte(strings.ReplaceAll(string(cfg.TargetPolicy), "gpt-4.1", "other"))
	must(g.RouteConfigManager().Update(ctx, "r", cfg))
	// CloseContext holds the gateway write lock while waiting for this Host
	// to drain. A live lookup must still see the removal and finish.
	g.mu.Lock()
	defer g.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		if err == nil || calls.Load() != 2 {
			t.Fatalf("removed model reached upstream: err=%v calls=%d", err, calls.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("builtin execution blocked on the gateway shutdown lock")
	}
}

func TestBuiltinLogicalModelUsesCallCapabilities(t *testing.T) {
	g, _, _ := controlPlaneGateway(t)
	routing := g.modelRouting()
	ctx := t.Context()
	if err := g.ProviderManager().CreateConfig(ctx, provider.ProviderConfig{Id: "p", ProviderType: "openai", BaseURL: "http://127.0.0.1:1/v1"}); err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	logical := modelcatalog.LogicalModel{ID: "chat", Strategy: modelcatalog.SelectionPriority, Candidates: []modelcatalog.ModelCandidate{
		{ProviderID: "p", UpstreamModel: "text", Priority: 3, CapabilityOverrides: modelcatalog.ModelCapabilityOverrides{Streaming: &no, Tools: &no}},
		{ProviderID: "p", UpstreamModel: "stream", Priority: 2, CapabilityOverrides: modelcatalog.ModelCapabilityOverrides{Streaming: &yes, Tools: &no}},
		{ProviderID: "p", UpstreamModel: "tools", Priority: 1, CapabilityOverrides: modelcatalog.ModelCapabilityOverrides{Streaming: &yes, Tools: &yes}},
	}}
	if err := g.ModelCatalog().CreateLogicalModel(ctx, logical); err != nil {
		t.Fatal(err)
	}
	cfg := providerRoute("r", "p")
	cfg.TargetPolicy = []byte(`{"type":"models","model_targets":[{"name":"alias","kind":"logical-model","logical_model_id":"chat"}]}`)
	if err := g.RouteConfigManager().Create(ctx, cfg, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		stream, tools bool
		want          string
	}{{false, false, "text"}, {true, false, "stream"}, {true, true, "tools"}, {false, true, "tools"}} {
		req := &provider.ChatRequest{Model: "alias"}
		if tc.tools {
			req.Options = []model.Option{model.WithTools([]*schema.ToolInfo{{Name: "task"}})}
		}
		routed, err := (liveChatProvider{routing: routing, routeID: "r"}).resolve(ctx, req, tc.stream)
		if err != nil {
			t.Fatal(err)
		}
		target, err := routed.route.ResolveTarget(ctx, routed.modelCatalog, routed.providerConfigs, routed.requestRequirements)
		if err != nil || target.UpstreamModel != tc.want {
			t.Fatalf("case=%+v target=%+v err=%v", tc, target, err)
		}
	}

	// An explicit native replay requirement should exclude all OpenAI
	// candidates before credentials or network calls, in both execution modes.
	chat, err := routing.ResolveChatModel(ctx, "r", "alias", false)
	if err != nil {
		t.Fatal(err)
	}
	required, err := provider.NewProtocolRequirementSet(map[provider.ProtocolFeature][]provider.RequirementReason{
		provider.FeatureAnthropicReasoningReplay: {provider.ReasonAnthropicSignedReasoning},
	})
	if err != nil {
		t.Fatal(err)
	}
	opt := provider.WithProtocolState(&provider.ProtocolState{Requirements: required})
	_, generateErr := chat.Generate(ctx, nil, opt)
	_, streamErr := chat.Stream(ctx, nil, opt)
	for _, err := range []error{generateErr, streamErr} {
		var gaps *provider.RequirementGapsError
		if !errors.As(err, &gaps) {
			t.Errorf("expected protocol capability gaps, got %v", err)
		}
	}
}
