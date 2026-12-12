package builtin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/pkg/agent"
)

func TestParseCancelMode(t *testing.T) {
	cases := map[string]struct {
		want    CancelMode
		wantErr bool
	}{
		"":         {want: CancelModeForce},
		"force":    {want: CancelModeForce},
		"graceful": {want: CancelModeGraceful},
		" force ":  {want: CancelModeForce},
		"nope":     {wantErr: true},
	}
	for in, want := range cases {
		got, err := ParseCancelMode(in)
		if want.wantErr {
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("ParseCancelMode(%q) err = %v, want ErrInvalidRequest", in, err)
			}
			continue
		}
		if err != nil || got != want.want {
			t.Fatalf("ParseCancelMode(%q) = %q, %v; want %q, nil", in, got, err, want.want)
		}
	}
}

type stalledStreamModel struct{ fakeChatModel }

func (*stalledStreamModel) Stream(ctx context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	reader, writer := schema.Pipe[*schema.Message](1)
	writer.Send(schema.AssistantMessage("partial", nil), nil)
	context.AfterFunc(ctx, writer.Close)
	return reader, nil
}

func TestCancelRunAfterFirstDelta(t *testing.T) {
	a := testAgent("triage")
	h := regressionHost(a, &fakeModelResolver{model: &stalledStreamModel{}}, nil)
	defer h.CloseContext(context.Background())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	sink := &collectedEvents{}
	err := h.ServeTurn(ctx, a.ID, TurnRequest{SessionID: "s", Input: "hello"}, func(ev TurnEvent) error {
		if ev.Event == EventDelta {
			if ok, err := h.CancelRun(a.ID, ev.RunID, CancelModeForce); !ok || err != nil {
				t.Fatalf("cancel during stream: ok=%t err=%v", ok, err)
			}
		}
		return sink.sink(ev)
	})
	done := sink.byName(EventDone)
	if err != nil || len(sink.byName(EventDelta)) != 1 || len(done) != 1 || done[0].StopReason != StopReasonCancelled {
		t.Fatalf("err=%v events=%v done=%+v", err, sink.names(), done)
	}
	if len(h.sessions.agents[a.ID]["s"].messages) != 0 {
		t.Fatal("cancelled stream committed partial history")
	}
}

func TestCancelTurnUnknownReturnsFalse(t *testing.T) {
	host := NewHost(Config{
		Agents: &fakeAgentSource{agents: map[string]agent.Agent{"triage": testAgent("triage")}},
		Models: &fakeModelResolver{model: replyModel("x")},
	})
	cancelled, err := host.CancelTurn("triage", "missing-session", CancelModeForce)
	if err != nil {
		t.Fatalf("CancelTurn() err = %v", err)
	}
	if cancelled {
		t.Fatal("CancelTurn() = true for an unknown turn, want false")
	}
	if len(host.ListInFlight()) != 0 {
		t.Fatal("ListInFlight() not empty for an idle host")
	}
}

func TestActivityRegistryDeregisterPreservesReplacement(t *testing.T) {
	r := newActivityRegistry()
	old := &inflightTurn{agentID: "triage", sessionID: "session-1"}
	newer := &inflightTurn{agentID: "triage", sessionID: "session-1"}
	r.register(old)
	r.register(newer)

	r.deregister(old)

	r.mu.Lock()
	got := r.turns[activityKey{"triage", newer.runID}]
	r.mu.Unlock()
	if got != newer {
		t.Fatalf("replacement entry = %p, want %p", got, newer)
	}
}

func TestActivityRegistryCancelReportsContribution(t *testing.T) {
	r := newActivityRegistry()
	r.register(&inflightTurn{
		agentID:   "triage",
		sessionID: "session-1",
		cancel: func(...adk.AgentCancelOption) (*adk.CancelHandle, bool) {
			return nil, false
		},
	})

	if r.cancel("triage", "session-1", CancelModeForce) {
		t.Fatal("cancel() = true when ADK reports that execution already ended")
	}
}

// TestServeTurnForceCancel drives a turn whose model call blocks, force-cancels
// it through the operator surface, and asserts the turn ends with a cancelled
// done, commits nothing, and is deregistered.
func TestServeTurnForceCancel(t *testing.T) {
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	model := &fakeChatModel{
		block:   block,
		started: started,
		script:  func(_ []*schema.Message) *schema.Message { return schema.AssistantMessage("late", nil) },
	}
	host := NewHost(Config{
		Agents: &fakeAgentSource{agents: map[string]agent.Agent{"triage": interactiveAgent("triage")}},
		Models: &fakeModelResolver{model: model},
		Tools:  fetchDocResolver("x"),
	})

	sink := &collectedEvents{}
	done := make(chan error, 1)
	go func() {
		done <- host.ServeTurn(context.Background(), "triage", TurnRequest{Input: "hi"}, sink.sink)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("model call did not start")
	}

	sessionID := ""
	for i := 0; i < 200; i++ {
		if inflight := host.ListInFlight(); len(inflight) == 1 {
			sessionID = inflight[0].SessionID
			if inflight[0].Operation != "turn" {
				t.Fatalf("in-flight operation = %q, want %q", inflight[0].Operation, "turn")
			}
			if !strings.HasPrefix(inflight[0].RunID, "run-") || inflight[0].RequestID != "" {
				t.Fatalf("in-flight correlation = %+v, want run ID only before an interrupt", inflight[0])
			}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if sessionID == "" {
		close(block)
		t.Fatal("no in-flight turn registered")
	}

	cancelled, err := host.CancelTurn("triage", sessionID, CancelModeForce)
	if err != nil || !cancelled {
		close(block)
		t.Fatalf("CancelTurn() = %v, %v; want true, nil", cancelled, err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled ServeTurn() returned err = %v", err)
		}
	case <-time.After(3 * time.Second):
		close(block)
		t.Fatal("ServeTurn did not return after force cancel")
	}
	close(block) // release the abandoned model goroutine

	dones := sink.byName(EventDone)
	if len(dones) != 1 || dones[0].StopReason != StopReasonCancelled {
		t.Fatalf("done events = %+v, want one with stop_reason %q", dones, StopReasonCancelled)
	}
	if len(sink.byName(EventContent)) != 0 {
		t.Fatalf("cancelled turn emitted content events: %+v", sink.byName(EventContent))
	}
	if got := host.ListInFlight(); len(got) != 0 {
		t.Fatalf("ListInFlight() = %+v after cancel, want empty", got)
	}

	// The aborted exchange committed nothing: the session history stays empty.
	host.sessions.mu.Lock()
	sess := host.sessions.agents["triage"][sessionID]
	msgs := 0
	if sess != nil {
		msgs = len(sess.messages)
	}
	host.sessions.mu.Unlock()
	if msgs != 0 {
		t.Fatalf("session history has %d messages after cancel, want 0", msgs)
	}
}

func TestServeTurnGracefulCancelPropagatesToSequentialChild(t *testing.T) {
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	model := &fakeChatModel{
		block:   block,
		started: started,
		script:  func(_ []*schema.Message) *schema.Message { return schema.AssistantMessage("late", nil) },
	}
	a := testAgent("triage")
	a.Runtime.Builtin.Topology = agent.BuiltinTopology{
		Kind:      agent.TopologyKindSequential,
		SubAgents: []agent.BuiltinSubAgent{{Name: "worker-1"}, {Name: "worker-2"}},
	}
	host := NewHost(Config{
		Agents: &fakeAgentSource{agents: map[string]agent.Agent{"triage": a}},
		Models: &fakeModelResolver{model: model},
	})

	sink := &collectedEvents{}
	done := make(chan error, 1)
	go func() {
		done <- host.ServeTurn(context.Background(), "triage", TurnRequest{Input: "hi"}, sink.sink)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("child model call did not start")
	}
	inflight := host.ListInFlight()
	if len(inflight) != 1 {
		close(block)
		t.Fatalf("ListInFlight() = %+v, want one turn", inflight)
	}
	cancelled, err := host.CancelTurn("triage", inflight[0].SessionID, CancelModeGraceful)
	if err != nil || !cancelled {
		close(block)
		t.Fatalf("CancelTurn() = %v, %v; want true, nil", cancelled, err)
	}
	close(block)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("gracefully cancelled ServeTurn() returned err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeTurn did not stop at the child model safe point")
	}
	dones := sink.byName(EventDone)
	if len(dones) != 1 || dones[0].StopReason != StopReasonCancelled {
		t.Fatalf("done events = %+v, want one with stop_reason %q", dones, StopReasonCancelled)
	}
}

func TestServeTurnForceCancelPropagatesToNestedLoopChild(t *testing.T) {
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	model := &fakeChatModel{
		block:   block,
		started: started,
		script:  func(_ []*schema.Message) *schema.Message { return schema.AssistantMessage("late", nil) },
	}
	a := testAgent("triage")
	a.Runtime.Builtin.Topology = agent.BuiltinTopology{
		Kind: agent.TopologyKindSequential,
		SubAgents: []agent.BuiltinSubAgent{{
			Name: "nested",
			Topology: &agent.BuiltinTopology{
				Kind:          agent.TopologyKindLoop,
				MaxIterations: 2,
				SubAgents:     []agent.BuiltinSubAgent{{Name: "leaf"}},
			},
		}},
	}
	host := NewHost(Config{
		Agents: &fakeAgentSource{agents: map[string]agent.Agent{"triage": a}},
		Models: &fakeModelResolver{model: model},
	})

	sink := &collectedEvents{}
	done := make(chan error, 1)
	go func() {
		done <- host.ServeTurn(context.Background(), "triage", TurnRequest{Input: "hi"}, sink.sink)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(block)
		t.Fatal("child model call did not start")
	}
	inflight := host.ListInFlight()
	if len(inflight) != 1 {
		close(block)
		t.Fatalf("ListInFlight() = %+v, want one turn", inflight)
	}
	cancelled, err := host.CancelTurn("triage", inflight[0].SessionID, CancelModeForce)
	if err != nil || !cancelled {
		close(block)
		t.Fatalf("CancelTurn() = %v, %v; want true, nil", cancelled, err)
	}
	defer close(block)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("force-cancelled ServeTurn() returned err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeTurn did not force-cancel the nested blocked model")
	}
	dones := sink.byName(EventDone)
	if len(dones) != 1 || dones[0].StopReason != StopReasonCancelled {
		t.Fatalf("done events = %+v, want one with stop_reason %q", dones, StopReasonCancelled)
	}
	if len(sink.byName(EventContent)) != 0 || len(host.ListInFlight()) != 0 {
		t.Fatal("force-cancelled nested turn retained content or in-flight state")
	}
	host.sessions.mu.Lock()
	session := host.sessions.agents["triage"][inflight[0].SessionID]
	messages := 0
	if session != nil {
		messages = len(session.messages)
	}
	host.sessions.mu.Unlock()
	if messages != 0 {
		t.Fatalf("cancelled nested turn committed %d messages", messages)
	}

}

func TestCancelRunAcrossRuntimeReplacement(t *testing.T) {
	model := replyModel("finished")
	model.started, model.block = make(chan struct{}, 2), make(chan struct{})
	defer close(model.block)
	h := NewHost(Config{Models: &fakeModelResolver{model: model}})
	start := func(id string) <-chan error {
		a := testAgent("triage")
		a.Runtime.Builtin.SystemPrompt = id
		h.PrepareDefinitions(t.Context(), []agent.Agent{a})()
		done := make(chan error, 1)
		go func() {
			sink := &collectedEvents{}
			err := h.ServeDefinition(t.Context(), a, TurnRequest{SessionID: "shared", RunID: id, Input: "hi"}, sink.sink)
			if events := sink.byName(EventDone); err == nil && (len(events) != 1 || events[0].StopReason != StopReasonCancelled) {
				err = errors.New("missing cancellation event")
			}
			done <- err
		}()
		select {
		case <-model.started:
		case err := <-done:
			t.Fatalf("run %s ended before reaching model: %v", id, err)
		case <-time.After(3 * time.Second):
			t.Fatalf("run %s did not start", id)
		}
		return done
	}
	old := start("old")
	current := start("current")
	if active := h.ListInFlight(); len(active) != 2 {
		t.Fatalf("runtime replacement lost a running turn: %+v", active)
	}
	if ok, err := h.CancelTurn("triage", "shared", CancelModeForce); ok || err != nil {
		t.Fatalf("ambiguous session cancel: %v, %v", ok, err)
	}
	for _, run := range []struct {
		id   string
		done <-chan error
	}{{"old", old}, {"current", current}} {
		if ok, err := h.CancelRun("triage", run.id, CancelModeForce); !ok || err != nil {
			t.Fatalf("cancel %s: %v, %v", run.id, ok, err)
		}
		select {
		case err := <-run.done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("cancel %s timed out", run.id)
		}
	}
}

func TestCancelRunAtFirstSessionEvent(t *testing.T) {
	a := testAgent("triage")
	h := regressionHost(a, &fakeModelResolver{model: replyModel("late")}, nil)
	defer h.CloseContext(context.Background())
	sink := &collectedEvents{}
	err := h.ServeTurn(t.Context(), a.ID, TurnRequest{Input: "hello"}, func(ev TurnEvent) error {
		if ev.Event == EventSession {
			if ok, err := h.CancelRun(a.ID, ev.RunID, CancelModeForce); !ok || err != nil {
				t.Fatalf("run not cancellable at first event: ok=%t err=%v", ok, err)
			}
		}
		return sink.sink(ev)
	})
	if done := sink.byName(EventDone); err != nil || len(done) != 1 || done[0].StopReason != StopReasonCancelled || len(sink.byName(EventContent)) != 0 {
		t.Fatalf("err=%v events=%v", err, sink.names())
	}
}

func TestCancelRunBeforeRunnerStarts(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           CancelMode
		waitForSession bool
	}{
		{"session wait", CancelModeForce, true},
		{"cold build", CancelModeGraceful, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAgent("triage")
			resolver := &blockingResolver{started: make(chan struct{}), release: make(chan struct{})}
			h := NewHost(Config{Models: resolver})
			defer h.CloseContext(context.Background())
			defer close(resolver.release)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if tc.waitForSession {
				holder, _, err := h.beginSession(ctx, a.ID, "s", "", Version(a), 0)
				if err != nil {
					t.Fatal(err)
				}
				defer holder.release()
			}
			sink := &collectedEvents{}
			done := make(chan error, 1)
			go func() {
				done <- h.ServeDefinition(ctx, a, TurnRequest{RunID: "waiting", SessionID: "s", Input: "hello"}, sink.sink)
			}()
			if tc.waitForSession {
				for {
					h.sessions.mu.Lock()
					waiting := h.sessions.agents[a.ID]["s"].busy == 2
					h.sessions.mu.Unlock()
					if waiting {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatal("turn did not wait for the session")
					case <-time.After(time.Millisecond):
					}
				}
			} else {
				select {
				case <-resolver.started:
				case <-ctx.Done():
					t.Fatal("build did not start")
				}
			}
			if ok, err := h.CancelRun(a.ID, "waiting", tc.mode); err != nil || !ok {
				t.Fatalf("cancel before runner start = %v, %v", ok, err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("cancellation did not unblock the turn")
			}
			end := sink.byName(EventDone)
			if len(sink.names()) != 2 || len(sink.byName(EventSession)) != 1 || len(end) != 1 ||
				end[0].RunID != "waiting" || end[0].SessionID != "s" || end[0].StopReason != StopReasonCancelled {
				t.Fatalf("events = %v, done = %+v", sink.names(), end)
			}
			if len(h.ListInFlight()) != 0 || h.State(a.ID).InflightTurns != 0 || h.State(a.ID).Materialized {
				t.Fatal("cancelled turn left active work or published a graph")
			}
		})
	}
}
