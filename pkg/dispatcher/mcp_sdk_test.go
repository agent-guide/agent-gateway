package dispatcher

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/configstore"
	"github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	"github.com/agent-guide/agent-gateway/pkg/configstore/sqlite"
	"github.com/agent-guide/agent-gateway/pkg/connector"
	connectormcp "github.com/agent-guide/agent-gateway/pkg/connector/mcp"
	"github.com/agent-guide/agent-gateway/pkg/gateway"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPIngressAgainstSDKUpstream(t *testing.T) {
	for _, modern := range []bool{false, true} {
		name := "2025-11-25"
		if modern {
			name = "2026-07-28"
		}
		t.Run(name, func(t *testing.T) {
			var closed atomic.Bool
			var toolPageRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					if modern || r.Header.Get("Mcp-Session-Id") != "sdk-test" {
						t.Errorf("unexpected session termination: %s", r.Header.Get("Mcp-Session-Id"))
					}
					closed.Store(true)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				var req struct {
					ID     any
					Method string
					Params map[string]any
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if modern {
					meta, _ := req.Params["_meta"].(map[string]any)
					if r.Header.Get("Mcp-Method") != req.Method || r.Header.Get("Mcp-Protocol-Version") != name || meta["io.modelcontextprotocol/protocolVersion"] != name {
						t.Errorf("missing modern protocol metadata for %s", req.Method)
					}
				}
				var result string
				switch req.Method {
				case "server/discover":
					if !modern {
						w.WriteHeader(http.StatusAccepted)
						return
					}
					result = `{"supportedVersions":["2026-07-28"],"capabilities":{"tools":{"listChanged":true},"resources":{"subscribe":true},"prompts":{},"completions":{}}}`
				case "initialize":
					if modern {
						t.Error("modern upstream received initialize")
					}
					w.Header().Set("Mcp-Session-Id", "sdk-test")
					result = `{"protocolVersion":"2025-11-25","capabilities":{"tools":{"listChanged":true},"resources":{"subscribe":true},"prompts":{},"completions":{}},"serverInfo":{"name":"upstream","version":"1"}}`
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
					return
				case "tools/list":
					switch req.Params["cursor"] {
					case "tools-cursor":
						toolPageRequests.Add(1)
						result = `{"nextCursor":"next-tools","ttlMs":60000,"cacheScope":"public","tools":[{"name":"echo","title":"Echo Tool","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object"},"outputSchema":{"type":"object"}}]}`
					case nil:
						result = `{"nextCursor":"next-tools","tools":[{"name":"echo","inputSchema":{"type":"object"}}]}`
					case "next-tools":
						result = `{"tools":[]}`
					default:
						t.Errorf("tools page got cursor %v", req.Params["cursor"])
						result = `{"tools":[]}`
					}
				case "tools/call":
					meta, _ := req.Params["_meta"].(map[string]any)
					token, _ := meta["progressToken"].(string)
					if token == "" || token == "client-token" {
						t.Errorf("tools/call did not use a session-local progress token: %q", token)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progressToken\":%q,\"progress\":2}}\n\n", token)
					fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":%s}\n\n", req.ID,
						`{"content":[{"type":"text","text":"tool output"}],"structuredContent":{"answer":42},"isError":true,"_meta":{"marker":true}}`)
					return
				case "resources/list":
					result = `{"nextCursor":"next-resources","resources":[{"name":"doc","uri":"file:///doc","mimeType":"text/plain"}]}`
				case "resources/templates/list":
					result = `{"nextCursor":"next-templates","resourceTemplates":[{"name":"doc","uriTemplate":"file:///{doc}"}]}`
				case "resources/read":
					if req.Params["uri"] != "file:///doc" {
						t.Errorf("unexpected resource URI: %v", req.Params["uri"])
					}
					result = `{"contents":[{"uri":"file:///doc","mimeType":"text/plain","text":"resource body"},{"uri":"file:///raw","blob":"AQI="}]}`
				case "prompts/list":
					result = `{"nextCursor":"next-prompts","prompts":[{"name":"brief"}]}`
				case "prompts/get":
					args, _ := req.Params["arguments"].(map[string]any)
					if args["count"] != float64(3) || args["label"] != "brief" {
						t.Errorf("prompt arguments changed: %v", args)
					}
					result = `{"messages":[{"role":"user","content":{"type":"text","text":"prompt body"}}]}`
				case "completion/complete":
					args, _ := req.Params["arguments"].(map[string]any)
					context, _ := req.Params["context"].(map[string]any)
					contextArgs, _ := context["arguments"].(map[string]any)
					if args["other"] != "value" || contextArgs["other"] != "value" {
						t.Errorf("completion arguments changed: %v", req.Params)
					}
					result = `{"completion":{"values":["match"],"hasMore":true,"total":2},"_meta":{"marker":true}}`
				default:
					t.Errorf("unexpected upstream method %s", req.Method)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID, "result": json.RawMessage(result),
				}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()

			creator, err := sqlite.Open(t.Context(), sqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			backend := configstore.NewBackend(creator)
			defer backend.Close()
			if err := schema.RegisterDefaultStores(backend); err != nil {
				t.Fatal(err)
			}
			gw := gateway.NewAgentGateway()
			if err := gw.Bootstrap(t.Context(), gateway.BootstrapOptions{ConfigStoreBackend: backend}); err != nil {
				t.Fatal(err)
			}
			defer gw.Close()
			manager := gw.ConnectorManager()
			cfg := connector.ConnectorConfig{ID: "sdk", Name: "SDK", Type: "mcp", MCP: &connectormcp.Config{
				Transport: connectormcp.TransportStreamableHTTP, URL: server.URL,
			}}
			if err := manager.Create(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			handler := NewHandler(gw, nil, nil, HandlerOptions{EnableMCP: true})
			route := routecore.RouteConfig{
				ID: "sdk-route", Kind: routecore.RouteKindMCP, Protocol: routecore.RouteProtocolMCP,
				MatchPolicy:  routecore.RouteMatchPolicy{PathPrefix: "/mcp"},
				TargetPolicy: json.RawMessage(`{"kind":"connector","connector_id":"sdk"}`),
			}
			if err := gw.RouteConfigManager().Create(t.Context(), route, "mcp"); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				method string
				params string
				want   []string
			}{
				{"initialize", `{"protocolVersion":"2025-03-26"}`, []string{`"protocolVersion":"2025-03-26"`, `"name":"agent-gateway"`, `"completions":{}`}},
				{"ping", `{}`, []string{`"result":{}`}},
				{"roots/list", `{}`, []string{`"roots":[]`}},
				{"tools/list", `{"cursor":"tools-cursor"}`, []string{`"name":"echo"`, `"nextCursor":"next-tools"`, `"title":"Echo Tool"`, `"readOnlyHint":true`, `"outputSchema":{"type":"object"}`}},
				{"tools/call", `{"name":"echo","_meta":{"progressToken":"client-token"}}`, []string{`"text":"tool output"`, `"structuredContent":{"answer":42}`, `"isError":true`, `"_meta":{"marker":true}`}},
				{"resources/list", `{"cursor":"r"}`, []string{`"mimeType":"text/plain"`, `"nextCursor":"next-resources"`}},
				{"resources/templates/list", `{"cursor":"rt"}`, []string{`"uriTemplate":"file:///{doc}"`, `"nextCursor":"next-templates"`}},
				{"resources/read", `{"uri":"file:///doc"}`, []string{`"text":"resource body"`, `"blob":"AQI="`}},
				{"prompts/list", `{"cursor":"p"}`, []string{`"name":"brief"`, `"nextCursor":"next-prompts"`}},
				{"prompts/get", `{"name":"brief","arguments":{"count":3,"label":"brief"}}`, []string{`"text":"prompt body"`}},
				{"completion/complete", `{"ref":{"type":"ref/prompt","name":"brief"},"argument":{"name":"one","value":"m"},"arguments":{"other":"value"}}`, []string{`"values":["match"]`, `"hasMore":true`, `"total":2`}},
				{"completion/complete", `{"ref":{"type":"ref/prompt","name":"brief"},"argument":{"name":"one","value":"m"},"context":{"arguments":{"other":"value"}}}`, []string{`"values":["match"]`, `"hasMore":true`, `"total":2`}},
			} {
				body := `{"jsonrpc":"2.0","id":9007199254740993,"method":"` + tc.method + `","params":` + tc.params + `}`
				request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)).WithContext(t.Context())
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				result := response.Body.String()
				if response.Code != http.StatusOK || !strings.Contains(result, `"id":9007199254740993`) || !strings.Contains(result, `"result":`) {
					t.Fatalf("%s returned HTTP %d: %s", tc.method, response.Code, result)
				}
				for _, want := range tc.want {
					if !strings.Contains(result, want) {
						t.Errorf("%s missing %s in %s", tc.method, want, result)
					}
				}
				if tc.method == "initialize" && (strings.Contains(result, `"listChanged"`) || strings.Contains(result, `"subscribe"`)) {
					t.Errorf("gateway advertised upstream-only capabilities: %s", result)
				}
			}
			progress := gw.MCPRuntimeRegistry().ListProgress()
			if len(progress) != 1 || progress[0].ProgressToken != "client-token" ||
				progress[0].RequestID != json.Number("9007199254740993") || progress[0].LastMethod != "tools/call" || progress[0].Progress != 2 {
				t.Fatalf("tracked tool progress = %+v", progress)
			}
			for _, fields := range []string{
				`"context":{"arguments":{"other":2}}`,
				`"context":{"arguments":{"other":"different"}},"arguments":{"other":"value"}`,
			} {
				body := `{"jsonrpc":"2.0","id":1,"method":"completion/complete","params":{"ref":{"type":"ref/prompt","name":"brief"},"argument":{"name":"one","value":"m"},` + fields + `}}`
				request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)).WithContext(t.Context())
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":-32602`) {
					t.Errorf("invalid completion context returned HTTP %d: %s", response.Code, response.Body.String())
				}
			}
			// An SDK page can be reused by multiple requests. A caller editing
			// both a tool and its schema must not mutate the cached page.
			catalog, err := manager.ListToolsPage(t.Context(), cfg.ID, "tools-cursor")
			if err != nil || len(catalog.Tools) != 1 {
				t.Fatalf("manager tools/list: %#v, %v", catalog, err)
			}
			catalog.Tools[0].Title = "local edit"
			catalog.Tools[0].InputSchema.(map[string]any)["type"] = "string"
			catalog, err = manager.ListToolsPage(t.Context(), cfg.ID, "tools-cursor")
			if err != nil || len(catalog.Tools) != 1 {
				t.Fatalf("repeat manager tools/list: %#v, %v", catalog, err)
			}
			if catalog.Tools[0].Title != "Echo Tool" || catalog.Tools[0].InputSchema.(map[string]any)["type"] != "object" {
				t.Fatalf("tool page exposed mutable SDK cache: %#v", catalog.Tools[0])
			}
			if modern && toolPageRequests.Load() != 1 {
				t.Fatalf("modern tool page was not cached: %d upstream requests", toolPageRequests.Load())
			}

			ingress := httptest.NewServer(handler)
			defer ingress.Close()
			client := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "1"}, nil)
			session, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{
				Endpoint: ingress.URL + "/mcp", DisableStandaloneSSE: true,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if got := session.InitializeResult().ProtocolVersion; got != connectormcp.ProtocolVersion {
				t.Errorf("gateway negotiated version %q", got)
			}
			page, err := session.ListTools(t.Context(), &sdk.ListToolsParams{Cursor: "tools-cursor"})
			if err != nil || page.NextCursor != "next-tools" || len(page.Tools) != 1 {
				t.Fatalf("SDK client tools/list: %#v, %v", page, err)
			}

			if err := manager.CloseContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			if closed.Load() == modern {
				t.Errorf("session termination=%t with modern=%t", closed.Load(), modern)
			}
		})
	}
}
