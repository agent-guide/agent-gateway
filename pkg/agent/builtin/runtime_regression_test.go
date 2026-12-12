package builtin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cloudwego/eino/adk"
	model "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
	"github.com/agent-guide/agent-gateway/pkg/connector/einotool"
	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

func regressionHost(a agent.Agent, r *fakeModelResolver, tools *fakeToolResolver) *Host {
	return NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{a.ID: a}}, Models: r, Tools: tools})
}

func TestMiddlewareCapabilitiesAndWorkingHistory(t *testing.T) {
	for _, which := range []string{"skill", "plantask", "summary"} {
		a := testAgent("a")
		mw := &agent.BuiltinMiddlewares{}
		a.Runtime.Builtin.Middlewares = mw
		switch which {
		case "skill":
			mw.Skill = &agent.BuiltinSkill{Enabled: true, Skills: []agent.BuiltinSkillDoc{{Name: "test", Description: "doc", Content: "test"}}}
		case "plantask":
			mw.PlanTask = &agent.BuiltinPlanTask{Enabled: true}
		case "summary":
			mw.Summarization = &agent.BuiltinSummarization{Enabled: true, TriggerTokens: 100}
		}
		var visible atomic.Int32
		model := &fakeChatModel{toolAwareScript: func(in []*schema.Message, infos []*schema.ToolInfo) *schema.Message {
			visible.Store(int32(len(infos)))
			return schema.AssistantMessage("OK", nil)
		}}
		r := &fakeModelResolver{model: model}
		h := regressionHost(a, r, nil)
		for _, q := range []string{strings.Repeat("Z", 2000), "another", "last"} {
			if err := h.ServeTurn(t.Context(), "a", TurnRequest{SessionID: "s", Input: q}, (&collectedEvents{}).sink); err != nil {
				t.Fatal(err)
			}
		}
		want := which != "summary"
		if len(r.requireToolsSeen) != 1 || r.requireToolsSeen[0] != want || (visible.Load() > 0) != want {
			t.Fatalf("%s: required=%v visible=%d", which, r.requireToolsSeen, visible.Load())
		}
		if which == "summary" {
			if len(model.requests) < 4 {
				t.Fatalf("no summary generated: %d requests", len(model.requests))
			}
			for _, in := range model.requests[1:] {
				for _, m := range in {
					if strings.Contains(m.Content, strings.Repeat("Z", 2000)) {
						t.Fatalf("raw input retained across compaction: %s", m.Role)
					}
				}
			}
			history := h.sessions.agents["a"]["s"].messages
			if len(history) < 2 || history[0].Role != schema.User || !strings.Contains(history[0].Content, "OK") || history[len(history)-1].Role != schema.Assistant {
				t.Fatalf("working context lost: %+v", history)
			}
			for _, m := range history {
				if m.Role == schema.System {
					t.Fatal("system prompt persisted")
				}
			}
		}
	}
}

func TestFailedDoneKeepsPriorHistory(t *testing.T) {
	for _, mode := range []string{"transcript", "summary"} {
		t.Run(mode, func(t *testing.T) {
			a := testAgent("a")
			if mode == "summary" {
				a.Runtime.Builtin.Middlewares = &agent.BuiltinMiddlewares{
					Summarization: &agent.BuiltinSummarization{Enabled: true, TriggerTokens: 100},
				}
			}
			h := regressionHost(a, &fakeModelResolver{model: replyModel("ok")}, nil)
			req := TurnRequest{SessionID: "s", Input: "keep"}
			if err := h.ServeTurn(t.Context(), a.ID, req, (&collectedEvents{}).sink); err != nil {
				t.Fatal(err)
			}
			req.Input = "discard"
			disconnected := errors.New("flush failed")
			err := h.ServeTurn(t.Context(), a.ID, req, func(ev TurnEvent) error {
				if ev.Event == EventDone {
					return disconnected
				}
				return nil
			})
			if !errors.Is(err, disconnected) {
				t.Fatalf("terminal delivery error = %v", err)
			}
			if history := h.sessions.agents[a.ID]["s"].messages; len(history) != 2 || history[0].Content != "keep" {
				t.Fatalf("history after delivery failure = %v", history)
			}
		})
	}
}

func TestDefaultLoopLimit(t *testing.T) {
	a := testAgent("a")
	a.Runtime.Builtin.Topology = agent.BuiltinTopology{Kind: "loop", SubAgents: []agent.BuiltinSubAgent{{Name: "worker"}}}
	var count atomic.Int32
	r := &fakeModelResolver{model: &fakeChatModel{scriptErr: func(in []*schema.Message) (*schema.Message, error) {
		if count.Add(1) == 12 {
			return nil, errors.New("test cutoff")
		}
		return schema.AssistantMessage("finished", nil), nil
	}}}
	h := regressionHost(a, r, nil)
	err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "q"}, (&collectedEvents{}).sink)
	if err != nil || count.Load() != 10 {
		t.Fatalf("loops=%d err=%v", count.Load(), err)
	}
}

func TestTrimCompleteExchanges(t *testing.T) {
	history := []*schema.Message{schema.UserMessage("old"), schema.AssistantMessage("", []schema.ToolCall{{ID: "x"}}), schema.ToolMessage("output", "x"), schema.AssistantMessage("answer", nil)}
	for range 99 {
		history = append(history, schema.UserMessage("another"), schema.AssistantMessage("ok", nil))
	}
	history = trimHistory(history)
	if len(history) != 198 || history[0].Role != schema.User {
		t.Fatalf("history length=%d", len(history))
	}
	if got := trimHistory([]*schema.Message{schema.UserMessage("old"), schema.AssistantMessage(strings.Repeat("x", maxSessionBytes), nil), schema.UserMessage("new")}); len(got) != 1 || got[0].Content != "new" {
		t.Fatalf("bad trim: %d", len(got))
	}
}

func TestSessionOwner(t *testing.T) {
	a := testAgent("a")
	m := replyModel("ok")
	h := regressionHost(a, &fakeModelResolver{model: m}, nil)
	for _, key := range []string{"A", "B"} {
		ctx := usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{RouteID: "r", VirtualKeyID: key})
		err := h.ServeTurn(ctx, "a", TurnRequest{Input: "message-" + key, SessionID: "shared"}, (&collectedEvents{}).sink)
		if key == "A" && err != nil || key == "B" && !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s: err=%v", key, err)
		}
	}
	if len(m.requests) != 1 {
		t.Fatal("foreign session reached model")
	}
}

func TestCustomToolApproval(t *testing.T) {
	a := interactiveAgent("a")
	a.Runtime.Builtin.Topology = agent.BuiltinTopology{Kind: "custom", Factory: t.Name()}
	if err := RegisterFactory(t.Name(), func(ctx context.Context, deps FactoryDeps, def *agent.BuiltinRuntime) (adk.Agent, error) {
		model, err := deps.Models.ResolveChatModel(ctx, "chat-main", "", true)
		if err != nil {
			return nil, err
		}
		tools, err := einotool.Tools(ctx, deps.Tools, "docs", "fetch_doc")
		if err != nil {
			return nil, err
		}
		return adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{Name: "custom", Model: model, ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: tools}}})
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { factoryMu.Lock(); delete(factories, t.Name()); factoryMu.Unlock() })
	tools := fetchDocResolver("abc")
	h := regressionHost(a, &fakeModelResolver{model: gatedToolModel()}, tools)
	sink := &collectedEvents{}
	err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "hello"}, sink.sink)
	if err != nil || tools.calls != 0 || len(sink.byName(EventPermission)) != 1 {
		t.Fatalf("err=%v calls=%d events=%v", err, tools.calls, sink.names())
	}
	p := sink.byName(EventPermission)[0]
	if err = h.ServeTurn(t.Context(), "a", TurnRequest{Permission: &TurnPermission{RequestID: p.RequestID, Decisions: []TurnPermissionDecision{{ActionID: p.Permission.Calls[0].ActionID, Outcome: "allow"}}}}, sink.sink); err != nil || tools.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, tools.calls)
	}
}

func TestConcurrentLimitAcrossDefinitions(t *testing.T) {
	a := testAgent("a")
	a.Runtime.Builtin.Limits = &agent.BuiltinLimits{MaxConcurrentTurns: 1}
	model := &fakeChatModel{started: make(chan struct{}, 2), block: make(chan struct{}), script: func([]*schema.Message) *schema.Message { return schema.AssistantMessage("done", nil) }}
	h := regressionHost(a, &fakeModelResolver{model: model}, nil)
	done := make(chan error, 2)
	start := func() { done <- h.ServeTurn(t.Context(), "a", TurnRequest{Input: "q"}, (&collectedEvents{}).sink) }
	go start()
	<-model.started
	a.UpdatedAt = a.UpdatedAt.Add(time.Second)
	h.agents = &fakeAgentSource{agents: map[string]agent.Agent{"a": a}}
	h.PrepareDefinitions(t.Context(), []agent.Agent{a})()
	go start()
	select {
	case err := <-done:
		if !errors.Is(err, ErrTurnLimitExceeded) || len(h.ListInFlight()) != 1 || h.State("a").InflightTurns != 1 {
			t.Errorf("admission=%v state=%+v", err, h.State("a"))
		}
	case <-time.After(time.Second):
		t.Error("second turn did not reject promptly")
	}
	close(model.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type countedTools struct {
	*fakeToolResolver
	calls atomic.Int32
}
type countedLease struct {
	execution.Lease
	r *countedTools
}

func (r *countedTools) Acquire(ctx context.Context, id string) (execution.Lease, error) {
	l, err := r.fakeToolResolver.Acquire(ctx, id)
	return countedLease{l, r}, err
}
func (l countedLease) CallTool(ctx context.Context, req execution.ToolCall) (execution.CallOutcome, error) {
	l.r.calls.Add(1)
	return execution.CallOutcome{Result: l.r.result}, nil
}

func TestDistinctActionsForParallelCalls(t *testing.T) {
	a := interactiveAgent("a")
	tools := a.Runtime.Builtin.Tools
	a.Runtime.Builtin.Tools = nil
	a.Runtime.Builtin.Topology = agent.BuiltinTopology{Kind: "parallel", SubAgents: []agent.BuiltinSubAgent{{Name: "alpha", SystemPrompt: "alpha", Tools: tools}, {Name: "beta", SystemPrompt: "beta", Tools: tools}}}
	var followups atomic.Int32
	var allowedArgs string
	m := &fakeChatModel{script: func(in []*schema.Message) *schema.Message {
		if in[len(in)-1].Content == "follow-up" {
			followups.Add(1)
			pairs := 0
			for i, msg := range in {
				if len(msg.ToolCalls) == 0 {
					continue
				}
				if i+1 >= len(in) || in[i+1].Role != schema.Tool || in[i+1].ToolCallID != msg.ToolCalls[0].ID {
					t.Errorf("unpaired call at index %d", i)
					continue
				}
				if allowed := msg.ToolCalls[0].Function.Arguments == allowedArgs; allowed != (in[i+1].Content == "abc") {
					t.Errorf("wrong branch result for %s: %q", msg.ToolCalls[0].Function.Arguments, in[i+1].Content)
				}
				pairs++
			}
			if pairs != 2 {
				t.Errorf("got %d tool exchanges", pairs)
			}
			return schema.AssistantMessage("ok", nil)
		}
		if in[len(in)-1].Role == schema.Tool {
			return schema.AssistantMessage("final", nil)
		}
		return schema.AssistantMessage("", []schema.ToolCall{{ID: "same", Type: "function", Function: schema.FunctionCall{Name: "fetch_doc", Arguments: `{"id":"` + in[0].Content + `"}`}}})
	}}
	ts := fetchDocResolver("abc")
	counter := &countedTools{fakeToolResolver: ts}
	h := NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{a.ID: a}}, Models: &fakeModelResolver{model: m}, Tools: counter})
	sink := &collectedEvents{}
	err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "hello", SessionID: "s"}, sink.sink)
	if err != nil || len(sink.byName(EventPermission)) != 1 {
		t.Fatalf("err=%v events=%v", err, sink.names())
	}
	ev := sink.byName(EventPermission)[0]
	calls := ev.Permission.Calls
	if len(calls) != 2 || calls[0].ActionID == calls[1].ActionID || calls[0].CallID != calls[1].CallID || calls[0].Arguments == calls[1].Arguments {
		t.Fatalf("calls=%+v", calls)
	}
	err = h.ServeTurn(t.Context(), "a", TurnRequest{SessionID: "s", Permission: &TurnPermission{RequestID: ev.RequestID, Decisions: []TurnPermissionDecision{{ActionID: calls[0].ActionID, Outcome: "allow"}}}}, sink.sink)
	if err != nil || counter.calls.Load() != 1 {
		t.Fatalf("one approval executed %d calls, err=%v", counter.calls.Load(), err)
	}
	allowedArgs = calls[0].Arguments
	err = h.ServeTurn(t.Context(), "a", TurnRequest{SessionID: "s", Input: "follow-up"}, sink.sink)
	if err != nil || followups.Load() != 2 {
		t.Fatalf("follow-up: calls=%d err=%v", followups.Load(), err)
	}
}

func TestReinterruptRotatesRequestAndAction(t *testing.T) {
	a := interactiveAgent("a")
	var n atomic.Int32
	m := &fakeChatModel{script: func(in []*schema.Message) *schema.Message {
		if n.Add(1) > 2 {
			return schema.AssistantMessage("final", nil)
		}
		return schema.AssistantMessage("", []schema.ToolCall{{ID: "same", Type: "function", Function: schema.FunctionCall{Name: "fetch_doc", Arguments: `{"id":"ok"}`}}})
	}}
	ts := fetchDocResolver("abc")
	h := regressionHost(a, &fakeModelResolver{model: m}, ts)
	sink := &collectedEvents{}
	err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "hello", SessionID: "s"}, sink.sink)
	if err != nil {
		t.Fatal(err)
	}
	first := sink.byName(EventPermission)[0]
	req := TurnRequest{SessionID: "s", Permission: &TurnPermission{RequestID: first.RequestID, Decisions: []TurnPermissionDecision{{ActionID: first.Permission.Calls[0].ActionID, Outcome: "allow"}}}}
	err = h.ServeTurn(t.Context(), "a", req, sink.sink)
	if err != nil || ts.calls != 1 || len(sink.byName(EventPermission)) != 2 {
		t.Fatalf("err=%v calls=%d events=%v", err, ts.calls, sink.names())
	}
	next := sink.byName(EventPermission)[1]
	if first.RequestID == next.RequestID || first.Permission.Calls[0].ActionID == next.Permission.Calls[0].ActionID {
		t.Fatal("approval identity reused")
	}
	if err = h.ServeTurn(t.Context(), "a", req, sink.sink); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("replay=%v", err)
	}
	req.Permission.RequestID = next.RequestID
	if err = h.ServeTurn(t.Context(), "a", req, sink.sink); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("stale action=%v", err)
	}
	req.Permission.Decisions[0].ActionID = next.Permission.Calls[0].ActionID
	if err = h.ServeTurn(t.Context(), "a", req, sink.sink); err != nil || ts.calls != 2 || len(h.checkpoints.data) != 0 {
		t.Fatalf("completion err=%v calls=%d", err, ts.calls)
	}
}

func TestDepthBeforeResume(t *testing.T) {
	a := interactiveAgent("a")
	a.Policy.MaxAgentDepth = 1
	ts := fetchDocResolver("ok")
	h := regressionHost(a, &fakeModelResolver{model: gatedToolModel()}, ts)
	c := func(d int) context.Context {
		return usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{AgentDepth: d})
	}
	sink := &collectedEvents{}
	err := h.ServeTurn(c(1), "a", TurnRequest{Input: "hello"}, sink.sink)
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("fresh at limit=%v", err)
	}
	sid, p := suspendOneTurnContext(t, c(0), h, "a")
	err = h.ServeTurn(c(1), "a", TurnRequest{SessionID: sid, Permission: &TurnPermission{RequestID: p.RequestID, Decisions: []TurnPermissionDecision{{ActionID: p.Calls[0].ActionID, Outcome: "allow"}}}}, sink.sink)
	if !errors.Is(err, ErrInvalidRequest) || ts.calls != 0 || len(h.Runtime().PendingPermissions) != 1 {
		t.Fatalf("resume at limit=%v calls=%d", err, ts.calls)
	}
}

type partialStreamModel struct {
	fakeChatModel
	calls atomic.Int32
}

func (m *partialStreamModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](3)
	if m.calls.Add(1) == 1 {
		sw.Send(schema.AssistantMessage("partial", nil), nil)
		sw.Send(nil, &provider.UpstreamError{Status: 503})
	} else {
		sw.Send(schema.AssistantMessage("retried", nil), nil)
	}
	sw.Close()
	return sr, nil
}

func TestStreamRetryDiscardsPartialAnswer(t *testing.T) {
	a := retryAgent("a", 2)
	m := &partialStreamModel{}
	h := regressionHost(a, &fakeModelResolver{model: m}, nil)
	sink := &collectedEvents{}
	err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "hello"}, sink.sink)
	deltas := sink.byName(EventDelta)
	if err != nil || m.calls.Load() != 2 || len(deltas) != 1 || deltas[0].Text != "retried" || len(sink.byName(EventContent)) != 1 {
		t.Fatalf("err=%v attempts=%d events=%v deltas=%+v", err, m.calls.Load(), sink.names(), deltas)
	}
}

type deadlineResolver struct{ seen bool }

func (r *deadlineResolver) ResolveChatModel(ctx context.Context, _ string, _ string, _ bool) (model.ToolCallingChatModel, error) {
	_, r.seen = ctx.Deadline()
	select {
	case <-ctx.Done():
		// A dependency can lose the context error during teardown.
		return nil, errors.New("resolver connection closed")
	case <-time.After(1100 * time.Millisecond):
		return replyModel("ok"), nil
	}
}

func TestColdBuildRespectsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := testAgent("a")
		a.Runtime.Builtin.Limits = &agent.BuiltinLimits{TurnTimeoutSeconds: 1}
		r := &deadlineResolver{}
		h := NewHost(Config{Models: r})
		defer h.CloseContext(context.Background())
		start := time.Now()
		err := h.ServeDefinition(t.Context(), a, TurnRequest{Input: "hello"}, (&collectedEvents{}).sink)
		if !r.seen || !errors.Is(err, context.DeadlineExceeded) || h.State("a").Materialized || time.Since(start) != time.Second {
			t.Fatalf("deadline=%v total=%v err=%v", r.seen, time.Since(start), err)
		}
	})
}

func TestDefinitionFingerprintAtEqualTimestamp(t *testing.T) {
	a := testAgent("a")
	source := &fakeAgentSource{agents: map[string]agent.Agent{a.ID: a}}
	m := replyModel("ok")
	h := NewHost(Config{Agents: source, Models: &fakeModelResolver{model: m}})
	for _, prompt := range []string{"old", "new"} {
		def := *a.Runtime.Builtin
		def.SystemPrompt = prompt
		a.Runtime.Builtin = &def
		source.agents[a.ID] = a
		h.PrepareDefinitions(t.Context(), []agent.Agent{a})()
		err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "hello"}, (&collectedEvents{}).sink)
		if err != nil {
			t.Fatal(err)
		}
		if got := m.requests[len(m.requests)-1][0].Content; got != prompt {
			t.Fatalf("configured=%s used=%s", prompt, got)
		}
	}
}

type changingRoutes struct {
	*fakeModelResolver
	version string
}

func (r *changingRoutes) RouteVersion(context.Context, []string) (string, error) {
	return r.version, nil
}

func TestResumeChecksRouteBeforeTool(t *testing.T) {
	a := interactiveAgent("a")
	r := &changingRoutes{&fakeModelResolver{model: gatedToolModel()}, "enabled"}
	tools := fetchDocResolver("ok")
	h := NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{"a": a}}, Models: r, Tools: tools})
	sid, p := suspendOneTurn(t, h, "a")
	r.version = "disabled"
	err := h.ServeTurn(t.Context(), "a", TurnRequest{SessionID: sid, Permission: &TurnPermission{RequestID: p.RequestID, Decisions: []TurnPermissionDecision{{ActionID: p.Calls[0].ActionID, Outcome: "allow"}}}}, (&collectedEvents{}).sink)
	if !errors.Is(err, ErrInvalidRequest) || tools.calls != 0 || len(h.checkpoints.data) != 0 || len(h.Runtime().PendingPermissions) != 0 {
		t.Fatalf("err=%v calls=%d", err, tools.calls)
	}
}

type blockingResolver struct {
	err              error
	calls            atomic.Int32
	started, release chan struct{}
}

func (r *blockingResolver) ResolveChatModel(ctx context.Context, _, _ string, _ bool) (model.ToolCallingChatModel, error) {
	if r.calls.Add(1) == 1 {
		close(r.started)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.release:
		if r.err != nil {
			return nil, r.err
		}
		return replyModel("ready"), nil
	}
}

func TestColdBuildSharedAndWaiterCanCancel(t *testing.T) {
	a := testAgent("a")
	r := &blockingResolver{started: make(chan struct{}), release: make(chan struct{})}
	h := NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{"a": a}}, Models: r})
	run := func(ctx context.Context) error {
		return h.ServeTurn(ctx, "a", TurnRequest{Input: "hi"}, (&collectedEvents{}).sink)
	}
	done := make(chan error, 2)
	go func() { done <- run(t.Context()) }()
	<-r.started
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter err=%v", err)
	}
	go func() { done <- run(t.Context()) }()
	close(r.release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if r.calls.Load() != 1 {
		t.Fatalf("cold builds=%d", r.calls.Load())
	}
}

func TestNestedModelDepth(t *testing.T) {
	for _, limit := range []int{1, 2} {
		a := testAgent("a")
		a.Policy.MaxAgentDepth = limit
		a.Runtime.Builtin.Topology = agent.BuiltinTopology{Kind: "sequential", SubAgents: []agent.BuiltinSubAgent{{Name: "child"}}}
		m := replyModel("ok")
		sink := &usage.InMemorySink{}
		h := NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{"a": a}}, Models: &fakeModelResolver{model: m}, Observer: usage.NewObserver(sink)})
		err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "hello"}, (&collectedEvents{}).sink)
		if limit == 1 {
			if err == nil || len(m.requests) != 0 {
				t.Fatalf("blocked child err=%v calls=%d", err, len(m.requests))
			}
		} else if err != nil || len(sink.Events) != 1 || sink.Events[0].(usage.LLMUsageEvent).AgentDepth != 1 {
			t.Fatalf("child err=%v events=%+v", err, sink.Events)
		}
	}
}

func TestDeepTaskDepth(t *testing.T) {
	for _, child := range []string{"general-purpose", "declared"} {
		for _, limit := range []int{1, 2} {
			a := testAgent("a")
			a.Policy.MaxAgentDepth = limit
			a.Runtime.Builtin.Topology = agent.BuiltinTopology{Kind: "deep", SubAgents: []agent.BuiltinSubAgent{{Name: "declared"}}}
			m := &fakeChatModel{script: func(in []*schema.Message) *schema.Message {
				if last := in[len(in)-1]; last.Role == schema.User && last.Content == "delegate" {
					return schema.AssistantMessage("", []schema.ToolCall{{ID: "task1", Type: "function", Function: schema.FunctionCall{
						Name: "task", Arguments: `{"subagent_type":"` + child + `","description":"child work"}`,
					}}})
				}
				return schema.AssistantMessage("finished", nil)
			}}
			sink := &usage.InMemorySink{}
			h := NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{"a": a}}, Models: &fakeModelResolver{model: m}, Observer: usage.NewObserver(sink)})
			err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "delegate"}, (&collectedEvents{}).sink)
			var depths []int
			for _, ev := range sink.Events {
				if e, ok := ev.(usage.LLMUsageEvent); ok {
					depths = append(depths, e.AgentDepth)
				}
			}
			if limit == 1 {
				if err == nil || !slices.Equal(depths, []int{0}) {
					t.Errorf("blocked %s: err=%v depths=%v", child, err, depths)
				}
			} else if err != nil || !slices.Equal(depths, []int{0, 1, 0}) {
				t.Errorf("allowed %s: err=%v depths=%v", child, err, depths)
			}
		}
	}
}

func TestSessionRetirementFencesLateRequests(t *testing.T) {
	ctx := usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{RouteID: "r", VirtualKeyID: "k"})
	a := testAgent("a")
	h := regressionHost(a, &fakeModelResolver{model: replyModel("answer")}, nil)
	publish := func(a agent.Agent) {
		if cleanup := h.PrepareDefinitions(ctx, []agent.Agent{a})(); cleanup != nil {
			cleanup(ctx)
		}
	}
	run := func(a agent.Agent) error {
		return h.ServeDefinition(ctx, a, TurnRequest{SessionID: "s", Input: "question"}, (&collectedEvents{}).sink)
	}
	publish(a)
	if err := run(a); err != nil {
		t.Fatal(err)
	}
	a.Name = "new display name"
	publish(a)
	if err := run(a); err != nil {
		t.Fatal(err)
	}
	if got := len(h.sessions.agents["a"]["s"].messages); got != 4 {
		t.Fatalf("metadata update lost history: %d messages", got)
	}
	old := a
	def := *a.Runtime.Builtin
	def.SystemPrompt = "changed runtime"
	a.Runtime.Builtin = &def
	publish(a)
	if err := run(old); !errors.Is(err, ErrInvalidRequest) || h.sessions.sessionCount("a") != 0 {
		t.Fatalf("retired definition reserved a session: %v", err)
	}
	if err := run(a); err != nil {
		t.Fatal(err)
	}
	if got := len(h.sessions.agents["a"]["s"].messages); got != 2 {
		t.Fatalf("runtime update retained old history: %d messages", got)
	}
}

func TestSummarySurvivesApproval(t *testing.T) {
	a := interactiveAgent("a")
	a.Runtime.Builtin.Middlewares = &agent.BuiltinMiddlewares{Summarization: &agent.BuiltinSummarization{Enabled: true, TriggerTokens: 1000}}
	// Only the original input crosses the threshold. The compact context
	// and tool result must reach the resumed model without a second summary.
	raw := strings.Repeat("Z", 12000)
	var n atomic.Int32
	m := &fakeChatModel{script: func(in []*schema.Message) *schema.Message {
		switch n.Add(1) {
		case 1:
			return schema.AssistantMessage("compact summary", nil)
		case 2:
			return gatedToolModel().script(in)
		default:
			return schema.AssistantMessage("done", nil)
		}
	}}
	tools := fetchDocResolver("result")
	h := regressionHost(a, &fakeModelResolver{model: m}, tools)
	sink := &collectedEvents{}
	if err := h.ServeTurn(t.Context(), a.ID, TurnRequest{SessionID: "s", Input: raw}, sink.sink); err != nil {
		t.Fatal(err)
	}
	if len(h.sessions.agents[a.ID]["s"].messages) != 0 || len(sink.byName(EventPermission)) != 1 {
		t.Fatalf("expected uncommitted approval, events=%v", sink.names())
	}
	p := sink.byName(EventPermission)[0]
	decision := &TurnPermission{RequestID: p.RequestID, Decisions: []TurnPermissionDecision{{ActionID: p.Permission.Calls[0].ActionID, Outcome: "allow"}}}
	if err := h.ServeTurn(t.Context(), a.ID, TurnRequest{SessionID: "s", Permission: decision}, sink.sink); err != nil {
		t.Fatal(err)
	}
	history := h.sessions.agents[a.ID]["s"].messages
	if tools.calls != 1 || len(history) < 2 || !strings.Contains(history[0].Content, "compact summary") || history[len(history)-1].Content != "done" {
		t.Fatalf("calls=%d model requests=%d history=%v", tools.calls, n.Load(), history)
	}
	for _, msg := range history {
		if msg.Role == schema.System || strings.Contains(msg.Content, raw) {
			t.Fatalf("persisted raw context in %s message", msg.Role)
		}
	}
}

func TestColdBuildFailureSharedOnlyByCurrentWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := testAgent("a")
		r := &blockingResolver{started: make(chan struct{}), release: make(chan struct{}), err: errors.New("model route unavailable")}
		h := NewHost(Config{Models: r})
		defer h.CloseContext(context.Background())
		build := func(ctx context.Context) error {
			_, err := h.entry(ctx, a, Version(a))
			return err
		}
		results := make(chan error, 4)
		for range cap(results) {
			go func() { results <- build(t.Context()) }()
		}
		<-r.started
		synctest.Wait()
		close(r.release)
		for range cap(results) {
			if err := <-results; !errors.Is(err, r.err) {
				t.Fatalf("build error: %v", err)
			}
		}
		if r.calls.Load() != 1 {
			t.Fatalf("same failing graph rebuilt %d times", r.calls.Load())
		}
		r.err = nil
		if err := build(t.Context()); err != nil || r.calls.Load() != 2 {
			t.Fatalf("new request did not rebuild: calls=%d, err=%v", r.calls.Load(), err)
		}
	})
}

func TestColdBuildWaiterTakesOverCancelledBuilder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := testAgent("a")
		r := &blockingResolver{started: make(chan struct{}), release: make(chan struct{})}
		h := NewHost(Config{Models: r})
		defer h.CloseContext(context.Background())
		build := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() { _, err := h.entry(ctx, a, Version(a)); done <- err }()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := build(ctx)
		<-r.started
		second := build(t.Context())
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("first builder: %v", err)
		}
		close(r.release)
		if err := <-second; err != nil || r.calls.Load() != 2 {
			t.Fatalf("waiter did not take over: calls=%d, err=%v", r.calls.Load(), err)
		}
	})
}
