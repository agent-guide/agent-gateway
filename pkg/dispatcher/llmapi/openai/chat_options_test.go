package openai_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/dispatcher"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/llmapi/anthropic"
	"github.com/agent-guide/agent-gateway/pkg/dispatcher/llmapi/cc"
	ingress "github.com/agent-guide/agent-gateway/pkg/dispatcher/llmapi/openai"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	upstream "github.com/agent-guide/agent-gateway/pkg/llm/provider/openai"
)

func captureChatRequest(t *testing.T, h dispatcher.LLMApiHandler, path, body string) map[string]json.RawMessage {
	t.Helper()
	calls := make(chan map[string]json.RawMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var fields map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
			t.Error(err)
		}
		calls <- fields
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"c","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	p, err := upstream.New(provider.ProviderConfig{BaseURL: server.URL, APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	prepared, _, err := h.PrepareLLMApiRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err = h.ServeLLMApi(rec, req, p, prepared); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || len(calls) != 1 {
		t.Fatalf("status=%d calls=%d body=%s", rec.Code, len(calls), rec.Body.String())
	}
	return <-calls
}

func TestChatSamplingOnWire(t *testing.T) {
	for _, h := range []dispatcher.LLMApiHandler{ingress.NewHandler(), anthropic.NewHandler(nil), cc.NewHandler(nil)} {
		path := "/v1/messages"
		if h.Name() == "openai" {
			path = "/v1/chat/completions"
		}
		for _, tc := range []struct{ fields, temperature, topP string }{
			{``, "", ""},
			{`,"temperature":null,"top_p":null`, "", ""},
			{`,"temperature":0`, "0", ""},
			{`,"top_p":0`, "", "0"},
			{`,"temperature":0.3,"top_p":0.7`, "0.3", "0.7"},
		} {
			t.Run(h.Name()+tc.fields, func(t *testing.T) {
				got := captureChatRequest(t, h, path, `{"model":"m","max_tokens":100,"messages":[{"role":"user","content":"hi"}]`+tc.fields+`}`)
				if string(got["temperature"]) != tc.temperature || string(got["top_p"]) != tc.topP {
					t.Fatalf("got temperature=%s top_p=%s, want %q and %q", got["temperature"], got["top_p"], tc.temperature, tc.topP)
				}
			})
		}
	}
}

func TestChatStrictToolReplay(t *testing.T) {
	const tools = `[{"type":"function","function":{"name":"save","strict":true,"parameters":{"type":"object","required":["n"],"properties":{"n":{"type":"integer","minimum":9007199254740993}},"additionalProperties":false}}},{"type":"function","function":{"name":"preview","strict":false}},{"type":"function","function":{"name":"cancel"}}]`
	const choice = `{"type":"function","function":{"name":"save"}}`
	const body = `{"model":"m","messages":[{"role":"user","content":"hi"}],"parallel_tool_calls":false,"tools":` + tools + `,"tool_choice":` + choice + `}`
	got := captureChatRequest(t, ingress.NewHandler(), "/v1/chat/completions", body)
	decode := func(raw string) any {
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		var value any
		if err := d.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if !reflect.DeepEqual(decode(string(got["tools"])), decode(tools)) || !reflect.DeepEqual(decode(string(got["tool_choice"])), decode(choice)) || string(got["parallel_tool_calls"]) != "false" {
		t.Fatalf("tools=%s choice=%s parallel=%s", got["tools"], got["tool_choice"], got["parallel_tool_calls"])
	}
}

func TestChatStrictToolRequirements(t *testing.T) {
	for _, flag := range []string{``, `,"strict":null`, `,"strict":true`, `,"strict":false`} {
		body := `{"model":"m","stream":true,"tools":[{"type":"function","function":{"name":"save"` + flag + `}}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		p, route, err := ingress.NewHandler().PrepareLLMApiRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		state := p.ChatRequest.ProtocolState
		if flag == "" || strings.Contains(flag, "null") {
			if state != nil || !route.ProtocolRequirements.Empty() {
				t.Fatalf("%q should remain portable", flag)
			}
			continue
		}
		if state == nil || !route.ProtocolRequirements.Equal(state.Requirements) || !route.RequireTools || !route.RequireStreaming {
			t.Fatalf("%q: missing or inconsistent requirements", flag)
		}
		missing := provider.MissingProtocolFeatures(route.ProtocolRequirements, nil)
		if len(missing) != 1 || missing[0] != provider.FeatureOpenAIChatStrictTools {
			t.Fatalf("unsupported provider missing %v", missing)
		}
		caps := provider.CapabilitiesForProviderType("openai")
		if len(provider.MissingProtocolFeatures(route.ProtocolRequirements, caps.ProtocolFeatures)) != 0 {
			t.Fatal("openai cannot serve strict tools")
		}
	}
}
