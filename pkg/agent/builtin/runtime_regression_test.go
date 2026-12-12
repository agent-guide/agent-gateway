package builtin

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	model "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/pkg/agent"
)

func regressionHost(a agent.Agent, r *fakeModelResolver, tools *fakeToolResolver) *Host {
	return NewHost(Config{Agents: &fakeAgentSource{agents: map[string]agent.Agent{a.ID: a}}, Models: r, Tools: tools})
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
