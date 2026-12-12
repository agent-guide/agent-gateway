package runtimebackend

import (
	"context"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
	b "github.com/agent-guide/agent-gateway/pkg/agent/builtin"
	x "github.com/agent-guide/agent-gateway/pkg/agent/execution"
)

func TestBuiltinApprovalLifecycle(t *testing.T) {
	for _, mode := range []string{"unanswered", "decided", "direct", "options", "input", "session", "caller", "action", "depth", "admin", "control"} {
		t.Run(mode, func(t *testing.T) {
			a := agent.Agent{ID: "gated", Name: "Gated", UpdatedAt: time.Now().UTC(), Runtime: agent.Runtime{Type: "builtin", Builtin: &agent.BuiltinRuntime{
				Model: agent.BuiltinModel{LLMRouteID: "chat"}, Tools: []agent.BuiltinToolSelection{{ConnectorID: "docs", Tools: []string{"fetch_doc"}}}, Permissions: &agent.BuiltinPermissions{Mode: "interactive", TimeoutSeconds: 1},
			}}, Routes: agent.Routes{LLMRouteIDs: []string{"chat"}}, Resources: agent.Resources{ConnectorIDs: []string{"docs"}}}
			a.Policy.MaxAgentDepth = 1
			ts := &hitlTools{}
			h := b.NewHost(b.Config{Agents: hitlAgentSource{a}, Models: hitlModelResolver{model: &hitlModel{}}, Tools: ts})
			br := x.NewPermissionBroker()
			defer br.Close(context.Background())
			runs := x.NewRunRegistry()
			be := NewBuiltinBackend(h, RuntimeControls{Runs: runs, Permissions: br})
			ctx := usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{RouteID: "r", VirtualKeyID: "k1"})
			run := func(ctx context.Context, req x.TurnRequest) error {
				seq, err := x.NewTurnSequencer(ctx, be, a, req)
				if err != nil {
					return err
				}
				_, err = seq.ServeSegment(ctx, be, a, req, func(e x.TurnEvent) error { return nil })
				return err
			}
			if err := run(ctx, x.TurnRequest{Input: "hello", SessionID: "s"}); err != nil {
				t.Fatal(err)
			}
			p := br.List(a.ID)[0]
			d := x.PermissionDecision{RequestID: p.RequestID, Decisions: []x.PermissionActionDecision{{ActionID: p.Actions[0].ActionID, Outcome: "allow"}}}
			req := x.TurnRequest{SessionID: "s", Permission: &d}
			switch mode {
			case "direct":
				// A caller with the same session and public IDs must not
				// bypass the Admin decision by going directly to the Host.
				if err := br.Resolve(ctx, a.ID, x.PermissionDecision{RequestID: p.RequestID, Outcome: "cancel"}); err != nil {
					t.Fatal(err)
				}
				attempt := b.TurnRequest{SessionID: "s", RunID: p.RunID, Permission: &b.TurnPermission{
					RequestID: p.RequestID, Decisions: []b.TurnPermissionDecision{{ActionID: p.Actions[0].ActionID, Outcome: "allow"}},
				}}
				if err := h.ServeTurn(ctx, a.ID, attempt, func(b.TurnEvent) error { return nil }); err == nil || ts.calls != 0 || len(h.Runtime().PendingPermissions) != 1 {
					t.Fatalf("direct call bypassed broker: err=%v calls=%d", err, ts.calls)
				}
				req.Permission = &x.PermissionDecision{RequestID: p.RequestID}
				if err := run(ctx, req); err != nil || runs.List(a.ID)[0].State != x.RunStateCancelled || ts.calls != 0 || len(h.Runtime().PendingPermissions) != 0 {
					t.Fatalf("failed to resume Admin cancellation: err=%v calls=%d", err, ts.calls)
				}
				return
			case "decided", "admin":
				if err := br.Resolve(ctx, a.ID, d); err != nil {
					t.Fatal(err)
				}
			case "caller", "depth":
				dims := usage.InteractionDimensions{RouteID: "r", VirtualKeyID: "k2"}
				if mode == "depth" {
					dims.VirtualKeyID = "k1"
					dims.AgentDepth = 1
				}
				if err := run(usage.ContextWithDimensions(ctx, dims), req); err == nil || len(br.List(a.ID)) != 1 {
					t.Fatalf("invalid resume err=%v", err)
				}
			case "action":
				req.Permission = &x.PermissionDecision{RequestID: p.RequestID, Decisions: []x.PermissionActionDecision{{ActionID: "bad", Outcome: "allow"}}}
			case "options":
				req.Options = x.TurnOptions{Version: x.TurnOptionsVersionV1, Runtime: []byte(`{"unknown":1}`)}
			case "input":
				req.Input = "test"
			case "session":
				req.SessionID = "wrong"
			}
			if mode == "unanswered" || mode == "decided" {
				deadline := time.Now().Add(4 * time.Second)
				for runs.List(a.ID)[0].State == x.RunStateRunning && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if runs.List(a.ID)[0].State != x.RunStateCancelled || ts.calls != 0 {
					t.Fatalf("expiry runs=%v calls=%d", runs.List(a.ID), ts.calls)
				}
			} else {
				if mode == "admin" {
					d.Decisions[0].Outcome = "deny"
					if err := run(ctx, req); err == nil || ts.calls != 0 || len(h.Runtime().PendingPermissions) != 1 {
						t.Fatalf("conflicting decision consumed an Admin approval: err=%v", err)
					}
					req.Permission = &x.PermissionDecision{RequestID: p.RequestID}
				}
				if mode == "input" || mode == "options" || mode == "session" || mode == "action" {
					if err := run(ctx, req); err == nil || len(br.List(a.ID)) != 1 || len(h.Runtime().PendingPermissions) != 1 || runs.List(a.ID)[0].State != x.RunStateRunning || ts.calls != 0 {
						t.Fatalf("invalid request consumed approval: err=%v", err)
					}
					req = x.TurnRequest{SessionID: "s", Permission: &d}
				}
				if err := run(ctx, req); err != nil {
					t.Fatal(err)
				}
				if runs.List(a.ID)[0].State != x.RunStateCompleted || ts.calls != 1 {
					t.Fatalf("runs=%v calls=%d", runs.List(a.ID), ts.calls)
				}
			}
			if len(br.List(a.ID)) != 0 || len(h.Runtime().PendingPermissions) != 0 {
				t.Fatal("orphaned permission")
			}
		})
	}
}
