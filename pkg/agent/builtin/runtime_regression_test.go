package builtin

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	model "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
)

func regressionHost(a agent.Agent, r *fakeModelResolver, tools *fakeToolResolver) *Host {
	return NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{a.ID: a}}, Models: r, Tools: tools})
}

func TestMiddlewareCapabilities(t *testing.T) {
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
		if err := h.ServeTurn(t.Context(), "a", TurnRequest{SessionID: "s", Input: "q"}, (&collectedEvents{}).sink); err != nil {
			t.Fatal(err)
		}
		want := which != "summary"
		if len(r.requireToolsSeen) != 1 || r.requireToolsSeen[0] != want || (visible.Load() > 0) != want {
			t.Fatalf("%s: required=%v visible=%d", which, r.requireToolsSeen, visible.Load())
		}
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

type deadlineResolver struct{ seen bool }

func (r *deadlineResolver) ResolveChatModel(ctx context.Context, _ string, _ string, _ bool) (model.ToolCallingChatModel, error) {
	_, r.seen = ctx.Deadline()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(1100 * time.Millisecond):
		return replyModel("ok"), nil
	}
}

func TestColdBuildRespectsDeadline(t *testing.T) {
	a := testAgent("a")
	a.Runtime.Builtin.Limits = &agent.BuiltinLimits{TurnTimeoutSeconds: 1}
	r := &deadlineResolver{}
	h := NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{a.ID: a}}, Models: r})
	start := time.Now()
	err := h.ServeTurn(t.Context(), "a", TurnRequest{Input: "hello"}, (&collectedEvents{}).sink)
	if !r.seen || !errors.Is(err, context.DeadlineExceeded) || h.State("a").Materialized {
		t.Fatalf("deadline=%v total=%v err=%v", r.seen, time.Since(start), err)
	}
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
