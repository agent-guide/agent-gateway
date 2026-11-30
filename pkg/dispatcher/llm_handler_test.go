package dispatcher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/gateway"
	llmroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

type localLLMApiHandler struct {
	providerWasNil bool
}

func (*localLLMApiHandler) Name() string                   { return "local-stub" }
func (*localLLMApiHandler) MatchLLMApi(*http.Request) bool { return true }
func (*localLLMApiHandler) PrepareLLMApiRequest(*http.Request) (*PreparedLLMApiRequest, llmroutepkg.RequestRequirements, error) {
	return &PreparedLLMApiRequest{Disposition: ExecutionLocal, Type: provider.LLMApiRequestTypeChat, RawRequest: struct{}{}}, llmroutepkg.RequestRequirements{}, nil
}
func (h *localLLMApiHandler) ServeLLMApi(w http.ResponseWriter, _ *http.Request, prov provider.Provider, _ *PreparedLLMApiRequest) error {
	h.providerWasNil = prov == nil
	w.WriteHeader(http.StatusOK)
	return nil
}

func TestHandlerLocalExecutionSkipsRoutedProvider(t *testing.T) {
	gw := gateway.NewAgentGateway()
	if err := gw.Bootstrap(context.Background(), gateway.BootstrapOptions{StaticProviderModels: fixtureProviderModels(mustRouteConfigs(t, []llmroutepkg.LLMRoute{{
		RouteMetadata: llmroutepkg.RouteMetadata{ID: "local-route", Protocol: llmroutepkg.RouteProtocol("local-stub"), MatchPolicy: llmroutepkg.RouteMatchPolicy{PathPrefix: "/"}},
		TargetPolicy:  &llmroutepkg.RouteModelPolicy{DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "must-not-resolve", UpstreamModel: "gpt-4.1"}}},
	}}), nil),
		StaticLLMRoutes: mustRouteConfigs(t, []llmroutepkg.LLMRoute{{
			RouteMetadata: llmroutepkg.RouteMetadata{ID: "local-route", Protocol: llmroutepkg.RouteProtocol("local-stub"), MatchPolicy: llmroutepkg.RouteMatchPolicy{PathPrefix: "/"}},
			TargetPolicy:  &llmroutepkg.RouteModelPolicy{DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "must-not-resolve", UpstreamModel: "gpt-4.1"}}},
		}}),
	}); err != nil {
		t.Fatal(err)
	}
	api := &localLLMApiHandler{}
	handler := NewHandler(gw, map[string]LLMApiHandler{"local-stub": api}, nil, HandlerOptions{})
	recorder := httptest.NewRecorder()
	if err := handler.Dispatch(recorder, httptest.NewRequest(http.MethodPost, "/local", strings.NewReader(`{}`)), nil); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK || !api.providerWasNil {
		t.Fatalf("status=%d providerWasNil=%v", recorder.Code, api.providerWasNil)
	}
}

func TestRequirementGapHasBoundedRejectionErrorType(t *testing.T) {
	err := &provider.RequirementGap{Candidate: provider.CandidateIdentity{ProviderType: "fixture"}, Missing: []provider.ProtocolFeature{provider.FeatureAnthropicNativeHistoryReplay}}
	if got := dispatchErrorType("resolve provider", err); got != "protocol_requirement_rejected" {
		t.Fatalf("error type = %q", got)
	}
}
