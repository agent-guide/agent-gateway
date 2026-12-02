package connector_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/connector"
	connectormcp "github.com/agent-guide/agent-gateway/pkg/connector/mcp"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// testRPCMessage is the wire fixture used by the mock legacy MCP servers.
type testRPCMessage struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method,omitempty"`
	Params  any    `json:"params,omitempty"`
	Result  any    `json:"result,omitempty"`
}

// streamableHTTPTestServer is a full fake Streamable HTTP MCP server.
// It routes by JSON-RPC method, assigns MCP-Session-Id on initialize,
// and records each incoming request for assertions.
type streamableHTTPTestServer struct {
	mu       sync.Mutex
	received []httpTestRequest
	// sseOnToolsCall, when true, makes tools/call respond with text/event-stream
	// instead of application/json.
	sseOnToolsCall bool
	// initializedStatus overrides the status returned for notifications/initialized.
	// When zero, the fake server returns 202 Accepted.
	initializedStatus int
}

type httpTestRequest struct {
	Method    string
	SessionID string // MCP-Session-Id header value
	AuthZ     string // Authorization header value
}

func (s *streamableHTTPTestServer) record(r *http.Request, method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received = append(s.received, httpTestRequest{
		Method:    method,
		SessionID: r.Header.Get("MCP-Session-Id"),
		AuthZ:     r.Header.Get("Authorization"),
	})
}

func (s *streamableHTTPTestServer) snapshot() []httpTestRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]httpTestRequest, len(s.received))
	copy(out, s.received)
	return out
}

func (s *streamableHTTPTestServer) handle(w http.ResponseWriter, r *http.Request) {
	var msg testRPCMessage
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.record(r, msg.Method)

	switch msg.Method {
	case "initialize":
		s.mu.Lock()
		sid := fmt.Sprintf("upstream-sid-%d", len(s.received))
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("MCP-Session-Id", sid)
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(testRPCMessage{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result: map[string]any{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]any{"tools": map[string]bool{"listChanged": true}},
				"serverInfo":      map[string]any{"name": "fake-http-mcp", "version": "0.1"},
			},
		})

	case "notifications/initialized":
		s.mu.Lock()
		status := s.initializedStatus
		s.mu.Unlock()
		if status == 0 {
			status = http.StatusAccepted
		}
		w.WriteHeader(status)

	case "tools/list":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(testRPCMessage{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result: map[string]any{
				"tools": []any{
					map[string]any{
						"name":        "echo",
						"description": "echoes input",
						"inputSchema": map[string]any{"type": "object"},
					},
				},
			},
		})
	case "resources/read":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": msg.ID,
			"error": jsonrpc.Error{Code: -32002, Message: "resource not found"},
		})

	case "tools/call":
		result := map[string]any{
			"content": []any{
				map[string]any{"type": "text", "text": "ok"},
			},
		}
		s.mu.Lock()
		useSSE := s.sseOnToolsCall
		s.mu.Unlock()

		if useSSE {
			payload, _ := json.Marshal(testRPCMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Result:  result,
			})
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			if params, ok := msg.Params.(map[string]any); ok {
				if meta, ok := params["_meta"].(map[string]any); ok {
					fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\n"+
						"data: \"params\":{\"progressToken\":%q,\"progress\":1,\"total\":0}}\n\n", meta["progressToken"])
				}
			}
			fmt.Fprintf(w, "data: %s\n\n", payload)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		} else {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(testRPCMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Result:  result,
			})
		}

	default:
		w.WriteHeader(http.StatusAccepted)
	}
}

// newStreamableHTTPTestConfig starts a fake Streamable HTTP MCP server and returns
// its connector config and a pointer to the server for inspection.
func newStreamableHTTPTestConfig(t *testing.T, id string) (connector.ConnectorConfig, *streamableHTTPTestServer) {
	t.Helper()
	srv := &streamableHTTPTestServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", srv.handle)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	cfg := connector.ConnectorConfig{
		ID:   id,
		Name: "fake-http-" + id, Type: "mcp", MCP: &connectormcp.Config{Transport: connectormcp.TransportStreamableHTTP,
			URL: ts.URL + "/mcp"},
	}
	return cfg, srv
}

func TestManagerStreamableHTTPInitialize(t *testing.T) {
	cfg, _ := newStreamableHTTPTestConfig(t, "http1")
	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	payload, err := mgr.Initialize(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if payload.ProtocolVersion != "2025-11-25" {
		t.Errorf("unexpected protocolVersion: %v", payload.ProtocolVersion)
	}
	if payload.ServerInfo == nil || payload.ServerInfo.Name != "fake-http-mcp" ||
		payload.Capabilities == nil || payload.Capabilities.Tools == nil || !payload.Capabilities.Tools.ListChanged {
		t.Fatalf("upstream handshake projection = %+v", payload)
	}
	payload.ServerInfo.Name = "edited"
	payload.Capabilities.Tools.ListChanged = false
	reloaded, err := mgr.Initialize(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ServerInfo.Name != "fake-http-mcp" || !reloaded.Capabilities.Tools.ListChanged {
		t.Fatal("editing the handshake response modified the cached session")
	}
}

func TestManagerStreamableHTTPInitializeAcceptsEmptyOKNotification(t *testing.T) {
	cfg, srv := newStreamableHTTPTestConfig(t, "http1-empty-ok")
	srv.mu.Lock()
	srv.initializedStatus = http.StatusOK
	srv.mu.Unlock()
	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	payload, err := mgr.Initialize(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if payload.ProtocolVersion != "2025-11-25" {
		t.Errorf("unexpected protocolVersion: %v", payload.ProtocolVersion)
	}
}

func TestManagerStreamableHTTPListTools(t *testing.T) {
	cfg, _ := newStreamableHTTPTestConfig(t, "http2")
	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tools, err := mgr.ListTools(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(tools))
	}
	if tools[0].Name != "echo" {
		t.Errorf("unexpected tool name: %q", tools[0].Name)
	}
	if schema, ok := tools[0].InputSchema.(map[string]any); !ok || schema["type"] != "object" {
		t.Errorf("unexpected input schema: %#v", tools[0].InputSchema)
	}
}

func TestManagerStreamableHTTPCallTool(t *testing.T) {
	cfg, _ := newStreamableHTTPTestConfig(t, "http3")
	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result, err := mgr.CallTool(ctx, cfg.ID, "echo", map[string]any{"input": "hello"}, nil)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result == nil || result.Content == nil {
		t.Fatal("expected non-nil content")
	}
}

// TestManagerStreamableHTTPCallToolSSEResponse verifies that progress delivered
// immediately before a text/event-stream result is available on return.
func TestManagerStreamableHTTPCallToolSSEResponse(t *testing.T) {
	cfg, srv := newStreamableHTTPTestConfig(t, "http4")
	srv.mu.Lock()
	srv.sseOnToolsCall = true
	srv.mu.Unlock()

	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	progress := make(chan connectormcp.UpstreamProgress, 1)
	result, err := mgr.CallTool(ctx, cfg.ID, "echo", nil, progress)
	if err != nil {
		t.Fatalf("CallTool via SSE response: %v", err)
	}
	select {
	case update := <-progress:
		if update.Progress != 1 || update.Total == nil || *update.Total != 0 {
			t.Fatalf("progress = %+v", update)
		}
	default:
		t.Fatal("upstream progress missing")
	}
	if result == nil || result.Content == nil {
		t.Fatal("expected non-nil content in SSE-delivered result")
	}
}

func TestManagerStreamableHTTPSessionReuse(t *testing.T) {
	cfg, srv := newStreamableHTTPTestConfig(t, "http5")
	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := mgr.ListTools(ctx, cfg.ID); err != nil {
		t.Fatalf("first ListTools: %v", err)
	}
	if _, err := mgr.ListTools(ctx, cfg.ID); err != nil {
		t.Fatalf("second ListTools: %v", err)
	}

	// initialize must only be called once across both ListTools invocations.
	reqs := srv.snapshot()
	initCount := 0
	for _, req := range reqs {
		if req.Method == "initialize" {
			initCount++
		}
	}
	if initCount != 1 {
		t.Errorf("expected initialize to be called once, got %d", initCount)
	}
}

// TestManagerStreamableHTTPSessionIDCarried verifies that after the initialize
// handshake the transport sends MCP-Session-Id on every subsequent request.
func TestManagerStreamableHTTPSessionIDCarried(t *testing.T) {
	cfg, srv := newStreamableHTTPTestConfig(t, "http6")
	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := mgr.ListTools(ctx, cfg.ID); err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	reqs := srv.snapshot()

	// All requests after initialize should carry a non-empty MCP-Session-Id.
	seenInit := false
	for _, req := range reqs {
		if req.Method == "initialize" {
			seenInit = true
			continue
		}
		if !seenInit {
			continue
		}
		if req.SessionID == "" {
			t.Errorf("request %q sent after initialize without MCP-Session-Id header", req.Method)
		}
	}
	if !seenInit {
		t.Fatal("initialize was never called")
	}
}

// TestManagerStreamableHTTPAuthHeader verifies that a configured API key is
// forwarded as an Authorization header on every request, including initialize.
func TestManagerStreamableHTTPAuthHeader(t *testing.T) {
	cfg, srv := newStreamableHTTPTestConfig(t, "http7")
	cfg.MCP.AuthConfig = &connectormcp.AuthConfig{
		Type:   "bearer",
		APIKey: "test-secret-key",
	}
	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := mgr.ListTools(ctx, cfg.ID); err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	reqs := srv.snapshot()
	if len(reqs) == 0 {
		t.Fatal("no requests recorded")
	}
	for _, req := range reqs {
		if req.AuthZ != "Bearer test-secret-key" {
			t.Errorf("request %q: expected Authorization 'Bearer test-secret-key', got %q", req.Method, req.AuthZ)
		}
	}
}

// A vanished session rejects the first call before execution. A failed reply
// on a live session does not prove that the tool can safely be called again.
func TestMCPToolRetryRequiresMissingSession(t *testing.T) {
	for _, mode := range []string{"missing_session", "missing_session_with_error", "uncertain_result"} {
		t.Run(mode, func(t *testing.T) {
			missingSession := mode != "uncertain_result"
			var calls, inits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				var req testRPCMessage
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var result string
				switch req.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", fmt.Sprint(inits.Add(1)))
					result = `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}`
				case "tools/list":
					result = `{"tools":[{"name":"write","inputSchema":{"type":"object"}}]}`
				case "tools/call":
					if calls.Add(1) == 1 {
						if missingSession {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusNotFound)
							if mode == "missing_session_with_error" {
								_ = json.NewEncoder(w).Encode(map[string]any{
									"jsonrpc": "2.0", "id": req.ID,
									"error": &jsonrpc.Error{Code: -32002, Message: "Session expired"},
								})
							}
						} else {
							w.WriteHeader(http.StatusBadGateway)
						}
						return
					}
					result = `{"content":[{"type":"text","text":"ok"}]}`
				default:
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(testRPCMessage{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
			}))
			defer server.Close()
			cfg := connector.ConnectorConfig{ID: "tool-retry", Name: "Tool retry", Type: "mcp", MCP: &connectormcp.Config{
				Transport: connectormcp.TransportStreamableHTTP, URL: server.URL,
			}}
			manager := newInMemoryManager(t, cfg)
			defer manager.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, err := manager.ListTools(ctx, cfg.ID); err != nil {
				t.Fatal(err)
			}
			_, err := manager.CallTool(ctx, cfg.ID, "write", nil, nil)
			if missingSession {
				if err != nil || calls.Load() != 2 || inits.Load() != 2 {
					t.Fatalf("missing session retry: calls=%d starts=%d err=%v", calls.Load(), inits.Load(), err)
				}
			} else if err == nil || calls.Load() != 1 || inits.Load() != 1 {
				t.Fatalf("ambiguous tool outcome replay: calls=%d starts=%d err=%v", calls.Load(), inits.Load(), err)
			}
		})
	}
}

func TestMCPResourceErrorKeepsHealthySession(t *testing.T) {
	upstream := &streamableHTTPTestServer{}
	server := httptest.NewServer(http.HandlerFunc(upstream.handle))
	defer server.Close()
	cfg := connector.ConnectorConfig{ID: "resource-error", Name: "Resource error", Type: "mcp", MCP: &connectormcp.Config{
		Transport: connectormcp.TransportStreamableHTTP, URL: server.URL,
	}}
	manager := newInMemoryManager(t, cfg)
	defer manager.Close()
	if _, err := manager.ListTools(t.Context(), cfg.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ReadResource(t.Context(), cfg.ID, "file:///missing", nil); err == nil {
		t.Fatal("expected resource error")
	}
	if _, err := manager.ListTools(t.Context(), cfg.ID); err != nil {
		t.Fatal(err)
	}
	var inits, reads int
	for _, request := range upstream.snapshot() {
		switch request.Method {
		case "initialize":
			inits++
		case "resources/read":
			reads++
		}
	}
	if inits != 1 || reads != 1 {
		t.Fatalf("initialize calls = %d, resource reads = %d; want 1 each", inits, reads)
	}
}

func TestMCPMissingSessionOnFirstOperationReconnectsOnce(t *testing.T) {
	var starts, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req testRPCMessage
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", fmt.Sprint(starts.Add(1)))
			result = `{"protocolVersion":"2025-11-25","capabilities":{"resources":{}}}`
		case "resources/list":
			if reads.Add(1) <= 2 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			result = `{"resources":[]}`
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(testRPCMessage{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
	}))
	defer server.Close()
	cfg := connector.ConnectorConfig{ID: "missing-first", Name: "Missing first session", Type: "mcp", MCP: &connectormcp.Config{
		Transport: connectormcp.TransportStreamableHTTP, URL: server.URL,
	}}
	manager := newInMemoryManager(t, cfg)
	defer manager.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := manager.ListResources(ctx, cfg.ID); err == nil || reads.Load() != 2 || starts.Load() != 2 {
		t.Fatalf("first operation: starts=%d reads=%d err=%v", starts.Load(), reads.Load(), err)
	}
	if _, err := manager.ListResources(ctx, cfg.ID); err != nil || reads.Load() != 3 || starts.Load() != 3 {
		t.Fatalf("next operation: starts=%d reads=%d err=%v", starts.Load(), reads.Load(), err)
	}
}

func TestMCPToolPaginationOnSessionReplacement(t *testing.T) {
	var starts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", fmt.Sprint(starts.Add(1)))
			result = `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}`
		case "tools/list":
			switch session := r.Header.Get("Mcp-Session-Id"); {
			case session == "1" && req.Params.Cursor == "":
				result = `{"tools":[{"name":"old","inputSchema":{"type":"object"}}],"nextCursor":"old-next"}`
			case session == "1" || session == "2" && req.Params.Cursor == "expired-next":
				w.WriteHeader(http.StatusNotFound)
				return
			case req.Params.Cursor == "":
				result = `{"tools":[{"name":"current","inputSchema":{"type":"object"}}],"nextCursor":"current-next"}`
			case session == "2" && req.Params.Cursor == "current-next":
				result = `{"tools":[{"name":"last","inputSchema":{"type":"object"}}]}`
			default:
				t.Errorf("unexpected session %q and cursor %q", session, req.Params.Cursor)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(testRPCMessage{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
	}))
	defer server.Close()
	cfg := connector.ConnectorConfig{ID: "catalog-retry", Name: "Catalog retry", Type: "mcp", MCP: &connectormcp.Config{
		Transport: connectormcp.TransportStreamableHTTP, URL: server.URL,
	}}
	manager := newInMemoryManager(t, cfg)
	defer manager.Close()
	tools, err := manager.ListTools(t.Context(), cfg.ID)
	if err != nil || starts.Load() != 2 || len(tools) != 2 || tools[0].Name != "current" || tools[1].Name != "last" {
		t.Fatalf("catalog = %v, sessions = %d, error = %v", tools, starts.Load(), err)
	}

	if _, err := manager.ListToolsPage(t.Context(), cfg.ID, "expired-next"); err == nil || starts.Load() != 2 {
		t.Fatalf("continuation should return the original failure without reconnecting: sessions = %d, error = %v", starts.Load(), err)
	}
	page, err := manager.ListToolsPage(t.Context(), cfg.ID, "")
	if err != nil || starts.Load() != 3 || page.NextCursor != "current-next" {
		t.Fatalf("restart from the first page: page = %v, sessions = %d, error = %v", page, starts.Load(), err)
	}
}
