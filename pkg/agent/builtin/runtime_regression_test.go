package builtin

import (
	"errors"
	"sync/atomic"
	"testing"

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
