package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/connector"
	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
	"github.com/agent-guide/agent-gateway/pkg/gateway/mcproute"
	mcptracking "github.com/agent-guide/agent-gateway/pkg/gateway/mcproute/tracking"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPBoundaryFailuresRecordErrorResult(t *testing.T) {
	for _, category := range []string{"invalid_arguments", "unknown_tool", "connector_unavailable", "generation_unavailable", "mutation_pending", "internal_error", "unsupported_capability"} {
		t.Run(category, func(t *testing.T) {
			events := &usage.InMemorySink{}
			span, ctx := usage.NewObserver(events).Begin(t.Context(), usage.InteractionDimensions{RouteKind: "mcp"})
			span.SetExtension(usage.MCPExtension{Method: "tools/call", ResultStatus: "success"})
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
			if err := (&handler{}).writeRequestError(response, request, nil, mcpRequest{ID: 1}, &execution.CallError{Category: category, Message: "rejected"}); err != nil {
				t.Fatal(err)
			}
			if category == "mutation_pending" && !strings.Contains(response.Body.String(), `"code":-32000`) {
				t.Fatalf("pending mutation has incorrect MCP mapping: %s", response.Body.String())
			}
			span.Finish(usage.InteractionOutcome{Success: false, StatusCode: response.Code})
			if len(events.Events) != 1 {
				t.Fatalf("events=%d", len(events.Events))
			}
			event := events.Events[0].(usage.MCPUsageEvent)
			if event.Success || event.ResultStatus != "error" {
				t.Fatalf("failed call recorded as success: %+v", event)
			}
		})
	}
}

func TestMCPRequestBodyLimitStatus(t *testing.T) {
	manager := connector.NewManager(nil)
	t.Cleanup(manager.Close)
	route := &mcproute.MCPRoute{RouteMetadata: mcproute.RouteMetadata{ID: "route"}, ConnectorID: "unused"}
	for _, tc := range []struct {
		name   string
		body   string
		status int
	}{
		{"oversize", strings.Repeat(" ", maxRequestBodyBytes+1), http.StatusRequestEntityTooLarge},
		{"malformed", `{"jsonrpc":`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, unknownLength := range []bool{false, true} {
				request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tc.body))
				if unknownLength {
					request.Body = io.NopCloser(strings.NewReader(tc.body))
					request.ContentLength = -1
				}
				response := httptest.NewRecorder()
				if err := Serve(response, request, route, manager, nil, nil); err != nil {
					t.Fatal(err)
				}
				if response.Code != tc.status {
					t.Fatalf("unknown length=%t: HTTP %d, want %d: %s", unknownLength, response.Code, tc.status, response.Body.String())
				}
			}
		})
	}
}

func TestIsNotification(t *testing.T) {
	t.Parallel()

	if !isNotification(mcpRequest{Method: "notifications/progress"}) {
		t.Fatal("expected notifications/progress without id to be treated as notification")
	}
	if isNotification(mcpRequest{ID: 1, Method: "notifications/progress"}) {
		t.Fatal("expected notification with id to be treated as request")
	}
	if isNotification(mcpRequest{Method: "tools/list"}) {
		t.Fatal("expected request method to not be treated as notification")
	}
}

func TestMCPRequestEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		id   string
		code int
	}{
		{"large ID and omitted version", `{"method":"ping","id":9007199254740993}`, `9007199254740993`, 0},
		{"invalid ID", `{"jsonrpc":"2.0","method":"ping","id":true}`, `null`, jsonrpc.CodeInvalidRequest},
		{"unexpected result", `{"jsonrpc":"2.0","method":"ping","id":"test","result":null}`, `"test"`, jsonrpc.CodeInvalidRequest},
		{"unexpected error", `{"jsonrpc":"2.0","method":"ping","id":"test","error":{"code":-1,"message":"test"}}`, `"test"`, jsonrpc.CodeInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tc.body))
			if err := Serve(response, request, &mcproute.MCPRoute{}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				ID    json.RawMessage    `json:"id"`
				Error struct{ Code int } `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			wantStatus := http.StatusOK
			if tc.code != 0 {
				wantStatus = http.StatusBadRequest
			}
			if response.Code != wantStatus || string(envelope.ID) != tc.id || envelope.Error.Code != tc.code {
				t.Fatalf("response = %d %s, want status %d, id %s and error code %d", response.Code, response.Body, wantStatus, tc.id, tc.code)
			}
		})
	}
}

func TestDecodeCompletionParamsPromptRef(t *testing.T) {
	t.Parallel()

	ref, argument, args, err := decodeCompletionParams(map[string]any{
		"ref": map[string]any{
			"type": "ref/prompt",
			"name": "summarize",
		},
		"argument": map[string]any{
			"name":  "language",
			"value": "zh",
		},
		"arguments": map[string]any{
			"tone": "formal",
		},
	})
	if err != nil {
		t.Fatalf("decodeCompletionParams returned error: %v", err)
	}
	if ref != (sdk.CompleteReference{Type: "ref/prompt", Name: "summarize"}) {
		t.Fatalf("unexpected ref: %#v", ref)
	}
	if argument != (sdk.CompleteParamsArgument{Name: "language", Value: "zh"}) {
		t.Fatalf("unexpected argument: %#v", argument)
	}
	if args["tone"] != "formal" {
		t.Fatalf("unexpected arguments: %#v", args)
	}
}

func TestDecodeCompletionParamsRejectsInvalidArgumentsMap(t *testing.T) {
	t.Parallel()

	_, _, _, err := decodeCompletionParams(map[string]any{
		"ref": map[string]any{
			"type": "ref/resource",
			"uri":  "file:///tmp/{name}",
		},
		"argument": map[string]any{
			"name": "name",
		},
		"arguments": map[string]any{
			"limit": 10,
		},
	})
	if err == nil {
		t.Fatal("expected error for non-string completion arguments")
	}
}

func TestCancelRequestCancelsInFlightRequest(t *testing.T) {
	t.Parallel()

	handler := &handler{tracking: mcptracking.NewRegistry()}
	route := &mcproute.MCPRoute{RouteMetadata: mcproute.RouteMetadata{ID: "route-1"}, ConnectorID: "svc-1"}
	msg := mcpRequest{
		ID:     "req-1",
		Method: "tools/call",
		Params: map[string]any{
			"_meta": map[string]any{"progressToken": "p1"},
		},
	}
	ctx, finish := handler.beginRequest(context.Background(), route, msg)
	defer finish(nil)

	cancelled, err := handler.cancelRequest(route, "req-1", "user requested")
	if err != nil {
		t.Fatalf("cancelRequest returned error: %v", err)
	}
	if !cancelled {
		t.Fatal("expected in-flight request to be cancelled")
	}
	if reason := handler.cancelReason(route, "req-1"); reason != "user requested" {
		t.Fatalf("unexpected cancel reason: %q", reason)
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("expected context to be cancelled, got %v", ctx.Err())
	}
}

func TestCancelRequestRejectsInitialize(t *testing.T) {
	t.Parallel()

	handler := &handler{tracking: mcptracking.NewRegistry()}
	route := &mcproute.MCPRoute{RouteMetadata: mcproute.RouteMetadata{ID: "route-1"}, ConnectorID: "svc-1"}
	_, finish := handler.beginRequest(context.Background(), route, mcpRequest{
		ID:     "init-1",
		Method: "initialize",
	})
	defer finish(nil)

	cancelled, err := handler.cancelRequest(route, "init-1", "bad client")
	if err == nil {
		t.Fatal("expected initialize cancellation to be rejected")
	}
	if cancelled {
		t.Fatal("expected initialize request to remain uncancelled")
	}
}

func TestHandleProgressNotificationStoresState(t *testing.T) {
	t.Parallel()

	handler := &handler{tracking: mcptracking.NewRegistry()}
	route := &mcproute.MCPRoute{RouteMetadata: mcproute.RouteMetadata{ID: "route-1"}, ConnectorID: "svc-1"}
	_, finish := handler.beginRequest(context.Background(), route, mcpRequest{
		ID:     "req-2",
		Method: "tools/call",
		Params: map[string]any{
			"_meta": map[string]any{"progressToken": "progress-1"},
		},
	})
	defer finish(nil)

	if err := handler.handleProgressNotification(route, map[string]any{
		"progressToken": "progress-1",
		"progress":      float64(2),
		"total":         float64(5),
		"message":       "working",
	}); err != nil {
		t.Fatalf("handleProgressNotification returned error: %v", err)
	}

	progresses := handler.tracking.ListProgress()
	if len(progresses) != 1 {
		t.Fatalf("expected one progress notification, got %#v", progresses)
	}
	progress := progresses[0]
	if progress.ProgressTokenKey != mcptracking.RouteProgressTokenKey("route-1", "progress-1") {
		t.Fatal("expected progress notification to be recorded")
	}
	if progress.RequestKey != mcptracking.RouteRequestKey("route-1", "req-2") {
		t.Fatalf("unexpected request key: %q", progress.RequestKey)
	}
	if progress.Message != "working" {
		t.Fatalf("unexpected progress message: %q", progress.Message)
	}
	if progress.Total == nil || *progress.Total != 5 {
		t.Fatalf("unexpected total: %#v", progress.Total)
	}
}
