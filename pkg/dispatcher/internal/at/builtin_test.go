package at

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"github.com/agent-guide/agent-gateway/internal/httpcapture"
	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
	builtinhost "github.com/agent-guide/agent-gateway/pkg/agent/builtin"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/agent/runtimebackend"
	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
)

type hitlAgentSource struct{ a agent.Agent }

func (s hitlAgentSource) Get(_ context.Context, id string) (agent.Agent, error) {
	if id != s.a.ID {
		return agent.Agent{}, agent.ErrAgentNotConfigured
	}
	return s.a, nil
}

type hitlModelResolver struct {
	model einomodel.ToolCallingChatModel
}

func (r hitlModelResolver) ResolveChatModel(context.Context, string, string, bool) (einomodel.ToolCallingChatModel, error) {
	return r.model, nil
}

type hitlModel struct {
	failAfterTool bool
	mu            sync.Mutex
	calls         int
	tools         []*schema.ToolInfo
}

func (m *hitlModel) Generate(_ context.Context, input []*schema.Message, _ ...einomodel.Option) (*schema.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := input[len(input)-1]
	if last.Role == schema.Tool {
		if m.failAfterTool {
			return nil, fmt.Errorf("internal-test-error")
		}
		return schema.AssistantMessage("result: "+last.Content, nil), nil
	}
	m.calls++
	return schema.AssistantMessage("", []schema.ToolCall{{ID: fmt.Sprintf("call-%d", m.calls), Type: "function", Function: schema.FunctionCall{Name: "fetch_doc", Arguments: `{"id":"x"}`}}}), nil
}

func (m *hitlModel) Stream(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	reader, writer := schema.Pipe[*schema.Message](1)
	writer.Send(msg, nil)
	writer.Close()
	return reader, nil
}

func (m *hitlModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	m.tools = tools
	return m, nil
}

type hitlTools struct{ calls int }

func (t *hitlTools) Acquire(context.Context, string) (execution.Lease, error) {
	return hitlLease{t}, nil
}

type hitlLease struct{ t *hitlTools }

func (l hitlLease) Descriptor() execution.Descriptor {
	return execution.Descriptor{ConnectorID: "tools", Type: "mcp"}
}
func (l hitlLease) Close() error { return nil }
func (l hitlLease) ListTools(context.Context) (execution.ToolCatalog, error) {
	return execution.ToolCatalog{Tools: []*sdk.Tool{{Name: "fetch_doc", Description: "Fetch", InputSchema: map[string]any{"type": "object"}}}}, nil
}
func (l hitlLease) CallTool(context.Context, execution.ToolCall) (execution.CallOutcome, error) {
	l.t.calls++
	return execution.CallOutcome{Result: &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "tool output"}}}}, nil
}

func hitlAgent() agent.Agent {
	return agent.Agent{
		ID: "gated", Name: "Gated", UpdatedAt: time.Now().UTC(),
		Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{
			Model:       agent.BuiltinModel{LLMRouteID: "chat-main"},
			Topology:    agent.BuiltinTopology{Kind: agent.TopologyKindSingle},
			Tools:       []agent.BuiltinToolSelection{{ConnectorID: "docs", Tools: []string{"fetch_doc"}}},
			Permissions: &agent.BuiltinPermissions{Mode: agent.PermissionModeInteractive},
		}},
		Routes:    agent.Routes{LLMRouteIDs: []string{"chat-main"}},
		Resources: agent.Resources{ConnectorIDs: []string{"docs"}},
	}
}

func TestBuiltinApprovalAndPublicErrors(t *testing.T) {
	a := hitlAgent()
	usageSink := &usage.InMemorySink{}
	observer := usage.NewObserver(usageSink)
	model := &hitlModel{}
	host := builtinhost.NewHost(builtinhost.Config{
		Agents: hitlAgentSource{a: a}, Models: hitlModelResolver{model: model},
		Tools: &hitlTools{}, Observer: observer,
	})
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	backend := runtimebackend.NewBuiltinBackend(host, runtimebackend.RuntimeControls{Runs: agentexecution.NewRunRegistry(), Permissions: broker})

	h := handler{logger: zap.NewNop()}
	generation := [32]byte{1}
	call := func(data string, status int) string {
		span, ctx := observer.Begin(t.Context(), usage.InteractionDimensions{RouteKind: "agent", RuntimeType: "builtin", AgentID: a.ID, RouteID: "r", VirtualKeyID: "K"})
		ctx = agent.WithVirtualKeyGeneration(ctx, generation)
		r := httptest.NewRequest("POST", "/turn", strings.NewReader(data)).WithContext(ctx)
		w := httptest.NewRecorder()
		rec := httpcapture.NewResponseRecorder(w)
		err := h.serveAgentTurn(rec, r, backend, a)
		span.Finish(usage.InteractionOutcome{Success: rec.StatusCode() < 400 && !rec.Failed(), StatusCode: rec.StatusCode()})
		body := w.Body.String()
		if w.Code != status || err != nil || strings.Contains(body, "internal-test-error") {
			t.Fatalf("status=%d err=%v body=%s", w.Code, err, body)
		}
		return body
	}
	first := call(`{"input":"hi","session_id":"s"}`, 200)
	p := broker.List(a.ID)[0]
	if !strings.Contains(first, p.Actions[0].ActionID) || !strings.Contains(first, "permission_required") {
		t.Fatal(first)
	}
	generation[0]++
	call(fmt.Sprintf(`{"permission":{"request_id":%q,"outcome":"cancel"}}`, p.RequestID), 404)
	generation[0]--
	for _, body := range []string{
		`{"permission":{"request_id":%[1]q,"decisions":[{"action_id":%[2]q,"outcome":"deny","outcome":"allow"}]}}`,
		`{"permission":{"request_id":%[1]q,"decisions":[{"action_id":%[2]q,"outcome":"deny","Outcome":"allow"}]}}`,
		`{"permission":{"request_id":%[1]q,"outcome":"cancel"},"Permission":{"request_id":%[1]q}}`,
	} {
		call(fmt.Sprintf(body, p.RequestID, p.Actions[0].ActionID), 400)
	}
	call(fmt.Sprintf(`{"session_id":"s","permission":{"request_id":%q,"decisions":[{"call_id":%q,"outcome":"allow"}]}}`, p.RequestID, p.Actions[0].ActionID), 400)
	call(fmt.Sprintf(`{"session_id":"s","permission":{"request_id":%q,"decisions":[{"action_id":%q,"outcome":"allow"}]}}`, p.RequestID, p.Actions[0].ActionID), 200)
	var interrupted, resumed bool
	for _, value := range usageSink.Events {
		if ev, ok := value.(usage.BuiltinUsageEvent); ok {
			interrupted = interrupted || ev.Success && ev.Operation == "turn" && ev.ResultStatus == "interrupted"
			resumed = resumed || ev.Success && ev.Operation == "resume" && ev.ResultStatus == "success"
		}
	}
	if !interrupted || !resumed {
		t.Fatalf("AT metrics missing: interrupted=%v resumed=%v", interrupted, resumed)
	}
	checkFailure := func(operation, result string, code agentexecution.ErrorCode) {
		t.Helper()
		ev := usageSink.Events[len(usageSink.Events)-1].(usage.BuiltinUsageEvent)
		if ev.Success || ev.Operation != operation || ev.StatusCode != 200 || ev.ResultStatus != result || ev.ErrorType != string(code) {
			t.Errorf("misreported SSE outcome: success=%t operation=%s HTTP=%d result=%s error=%s", ev.Success, ev.Operation, ev.StatusCode, ev.ResultStatus, ev.ErrorType)
		}
	}
	call(`{"input":"cancel me","session_id":"cancel"}`, 200)
	p = broker.List(a.ID)[0]
	call(fmt.Sprintf(`{"permission":{"request_id":%q,"outcome":"cancel"}}`, p.RequestID), 200)
	checkFailure("resume", "cancelled", agentexecution.ErrorTurnCancelled)
	model.failAfterTool = true
	call(`{"input":"again","session_id":"different"}`, 200)
	p = broker.List(a.ID)[0]
	if body := call(fmt.Sprintf(`{"permission":{"request_id":%q,"decisions":[{"action_id":%q,"outcome":"allow"}]}}`, p.RequestID, p.Actions[0].ActionID), 200); strings.Count(body, "event: error") != 1 || !strings.Contains(body, "turn_failed") {
		t.Fatalf("terminal response=%s", body)
	}
	checkFailure("resume", "error", agentexecution.ErrorTurnFailed)
	a.Runtime.Builtin.Tools = nil
	host = builtinhost.NewHost(builtinhost.Config{Agents: hitlAgentSource{a}, Models: hitlModelResolver{model: &failedModel{}}})
	backend = runtimebackend.NewBuiltinBackend(host)
	if body := call(`{"input":"hi"}`, 200); strings.Count(body, "event: error") != 1 || !strings.Contains(body, "turn_failed") {
		t.Fatalf("terminal response=%s", body)
	}
	checkFailure("turn", "error", agentexecution.ErrorTurnFailed)
}

type failedModel struct{ hitlModel }

func (*failedModel) Stream(context.Context, []*schema.Message, ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, fmt.Errorf("internal-test-error")
}

// A buffered HTTP writer can accept the frame and fail only at Flush.
type failingFlushWriter struct {
	*httptest.ResponseRecorder
	event string
}

func (w *failingFlushWriter) FlushError() error {
	if strings.Contains(w.Body.String(), "event: "+w.event+"\n") {
		return fmt.Errorf("peer disconnected")
	}
	return nil
}

func TestApprovalFlushFailureRetiresContinuation(t *testing.T) {
	for _, event := range []string{agentexecution.EventPermission, agentexecution.EventDone} {
		t.Run(event, func(t *testing.T) {
			a := hitlAgent()
			host := builtinhost.NewHost(builtinhost.Config{
				Models: hitlModelResolver{model: &hitlModel{}}, Tools: &hitlTools{},
			})
			broker := agentexecution.NewPermissionBroker()
			defer broker.Close(context.Background())
			runs := agentexecution.NewRunRegistry()
			backend := runtimebackend.NewBuiltinBackend(host, runtimebackend.RuntimeControls{Runs: runs, Permissions: broker})
			w := &failingFlushWriter{httptest.NewRecorder(), event}
			r := httptest.NewRequest("POST", "/turn", strings.NewReader(`{"input":"hi","session_id":"s"}`))
			h := handler{logger: zap.NewNop()}
			if err := h.serveAgentTurn(w, r, backend, a); err != nil {
				t.Fatal(err)
			}
			entries := runs.List(a.ID)
			if !strings.Contains(w.Body.String(), "event: "+event+"\n") || len(entries) != 1 || entries[0].State != agentexecution.RunStateFailed || len(broker.List(a.ID)) != 0 || len(host.Runtime().PendingPermissions) != 0 {
				t.Fatalf("failed %s delivery: runs=%+v broker=%d host=%d", event, entries, len(broker.List(a.ID)), len(host.Runtime().PendingPermissions))
			}
		})
	}
}

// Some provider adapters report an opaque transport error when the turn
// context expires. The client should still see the gateway's own timeout.
type timeoutModel struct{ hitlModel }

func (*timeoutModel) Stream(ctx context.Context, _ []*schema.Message, _ ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	<-ctx.Done()
	return nil, fmt.Errorf("transport stopped")
}

func TestBuiltinTurnDeadlineReportsBackendTimeout(t *testing.T) {
	a := hitlAgent()
	a.Runtime.Builtin.Tools = nil
	a.Runtime.Builtin.Limits = &agent.BuiltinLimits{TurnTimeoutSeconds: 1}
	host := builtinhost.NewHost(builtinhost.Config{Models: hitlModelResolver{model: &timeoutModel{}}})
	defer host.CloseContext(context.Background())
	backend := runtimebackend.NewBuiltinBackend(host)
	h := handler{logger: zap.NewNop()}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/turn", strings.NewReader(`{"input":"wait"}`))
	if err := h.serveAgentTurn(w, r, backend, a); err != nil {
		t.Fatal(err)
	}
	body := w.Body.String()
	if strings.Count(body, "event: error") != 1 || !strings.Contains(body, `"error_type":"backend_timeout"`) || strings.Contains(body, "transport stopped") || strings.Contains(body, "event: done") {
		t.Fatalf("terminal response: %s", body)
	}
}
