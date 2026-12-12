package connector_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/connector"
	connectormcp "github.com/agent-guide/agent-gateway/pkg/connector/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMain intercepts the test binary when it is re-launched as a fake MCP
// stdio server (MCP_STDIO_TEST_SERVER=1). In that mode it runs a minimal
// JSON-RPC server on stdin/stdout and exits without running any tests.
func TestMain(m *testing.M) {
	switch os.Getenv("MCP_STDIO_TEST_SERVER") {
	case "1":
		runFakeMCPServer()
		os.Exit(0)
	case "sdk":
		server := sdk.NewServer(&sdk.Implementation{Name: "stdio-test", Version: "1"}, nil)
		server.AddTool(&sdk.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}},
			func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				if req.ProtocolVersion() != "2026-07-28" {
					return nil, errors.New("stdio client did not negotiate the modern protocol")
				}
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(req.Params.Arguments)}}}, nil
			})
		if err := server.Run(context.Background(), &sdk.StdioTransport{}); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runFakeMCPServer reads JSON-RPC messages from stdin and writes responses to
// stdout, simulating a minimal MCP server over stdio.
func runFakeMCPServer() {
	enc := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var msg testRPCMessage
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			_ = enc.Encode(testRPCMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Result: map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "fake-mcp", "version": "0.1"},
				},
			})
		case "notifications/initialized":
			// notification — no response
		case "tools/list":
			_ = enc.Encode(testRPCMessage{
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
			if marker := os.Getenv("MCP_STDIO_BLOCKED_WRITE"); marker != "" {
				// Read the first byte of the next request, then leave its
				// remaining payload blocked on the pipe until teardown.
				if _, err := os.Stdin.Read(make([]byte, 1)); err != nil {
					return
				}
				_ = os.WriteFile(marker, []byte("blocked"), 0600)
				time.Sleep(30 * time.Second)
				return
			}
		case "tools/call":
			_ = enc.Encode(testRPCMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Result: map[string]any{
					"structuredContent": map[string]any{"order_id": json.Number("9007199254740993")},
					"content": []any{
						map[string]any{"type": "text", "text": "ok"},
					},
				},
			})
		}
	}
}

// newFakeStdioConfig returns an ConnectorConfig that launches this test
// binary as a fake MCP stdio server.
func newFakeStdioConfig(id string) connector.ConnectorConfig {
	return connector.ConnectorConfig{
		ID:   id,
		Name: "fake-stdio-" + id, Type: "mcp", MCP: &connectormcp.Config{Transport: connectormcp.TransportStdio,
			Command: os.Args[0],
			// -test.run=^$ ensures the subprocess runs TestMain and exits before
			// any test function is executed.
			Args: []string{"-test.run=^$"},
			Env:  map[string]string{"MCP_STDIO_TEST_SERVER": "1"}},
	}
}

func newInMemoryManager(t *testing.T, cfgs ...connector.ConnectorConfig) *connector.Manager {
	t.Helper()
	store := newTestConfigStore(t)
	mgr := connector.NewManager(store)
	t.Cleanup(mgr.Close)
	ctx := context.Background()
	for _, cfg := range cfgs {
		if err := mgr.Create(ctx, cfg); err != nil {
			t.Fatalf("create connector %q: %v", cfg.ID, err)
		}
	}
	return mgr
}

func TestManagerStdioInitialize(t *testing.T) {
	cfg := newFakeStdioConfig("svc1")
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

func TestManagerStdioListTools(t *testing.T) {
	cfg := newFakeStdioConfig("svc2")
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
}

func TestManagerStdioCallTool(t *testing.T) {
	cfg := newFakeStdioConfig("svc3")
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
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil || string(raw) != `{"order_id":9007199254740993}` {
		t.Fatalf("structured tool result lost precision: %s, err=%v", raw, err)
	}
}

func TestManagerStdioSessionReuse(t *testing.T) {
	cfg := newFakeStdioConfig("svc4")
	mgr := newInMemoryManager(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Two consecutive calls must reuse the same session (no reconnect).
	if _, err := mgr.ListTools(ctx, cfg.ID); err != nil {
		t.Fatalf("first ListTools: %v", err)
	}
	if _, err := mgr.ListTools(ctx, cfg.ID); err != nil {
		t.Fatalf("second ListTools: %v", err)
	}
}

func TestStdioSessionSurvivesInitializingRequestCompletion(t *testing.T) {
	cfg := newFakeStdioConfig("persistent")
	manager := newInMemoryManager(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	if _, err := manager.Initialize(ctx, cfg.ID); err != nil {
		cancel()
		t.Fatal(err)
	}
	before := manager.GetGatewaySession(cfg.ID)
	cancel()
	// A request lifetime must not be the lifetime of its cached subprocess.
	if _, err := manager.ListTools(t.Context(), cfg.ID); err != nil {
		t.Fatal(err)
	}
	after := manager.GetGatewaySession(cfg.ID)
	if before.ID != after.ID {
		t.Fatal("request completion killed cached stdio process")
	}
	closeCtx, closeCancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer closeCancel()
	if err := manager.CloseContext(closeCtx); err != nil {
		t.Fatal(err)
	}
	if session := manager.GetGatewaySession(cfg.ID); session == nil || session.State != connectormcp.SessionStateClosed {
		t.Fatal("shutdown retained ready subprocess session")
	}
}

func TestManagerModernSDKStdio(t *testing.T) {
	cfg := newFakeStdioConfig("stdio-sdk")
	cfg.MCP.Env["MCP_STDIO_TEST_SERVER"] = "sdk"
	manager := newInMemoryManager(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := manager.CallTool(ctx, cfg.ID, "echo", map[string]any{"input": "ok"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Content) != 1 {
		t.Fatalf("unexpected tool content: %#v", result.Content)
	}
	if content, ok := result.Content[0].(*sdk.TextContent); !ok || content.Text != `{"input":"ok"}` {
		t.Fatalf("unexpected tool output: %#v", result.Content)
	}
	if err := manager.CloseContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestStdioCancellationUnblocksWrites(t *testing.T) {
	t.Run("operation", func(t *testing.T) { testStdioBlockedWrite(t, false) })
	t.Run("shutdown", func(t *testing.T) { testStdioBlockedWrite(t, true) })
}

func testStdioBlockedWrite(t *testing.T, shutdown bool) {
	t.Helper()
	cfg := newFakeStdioConfig("stdio-blocked")
	marker := filepath.Join(t.TempDir(), "request-started")
	cfg.MCP.Env["MCP_STDIO_BLOCKED_WRITE"] = marker
	manager := newInMemoryManager(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := manager.CallTool(ctx, cfg.ID, "echo", map[string]any{"input": strings.Repeat("x", 1<<20)}, nil)
		finished <- err
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("tool returned before writing to the blocked process: %v", err)
		case <-ctx.Done():
			t.Fatal("stdio command did not start reading the tool request")
		case <-ticker.C:
		}
	}
	closeCtx, closeCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer closeCancel()
	if shutdown {
		if err := manager.CloseContext(closeCtx); errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown could not unblock the write: %v", err)
		}
	} else {
		cancel()
	}
	select {
	case err := <-finished:
		if err == nil || !shutdown && !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted tool call error = %v", err)
		}
	case <-closeCtx.Done():
		t.Fatal("stdio write remained blocked after cancellation")
	}
}
