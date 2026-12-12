package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	acptransport "github.com/agent-guide/agent-gateway/pkg/acp/transport"
)

func TestPermissionBrokerResolveIsOneShot(t *testing.T) {
	b := newPermissionBroker()
	pending, err := b.create("svc", "s1", json.RawMessage(`{"sessionId":"s1","options":[]}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := b.list(); len(got) != 1 || got[0].RequestID != pending.info.RequestID || got[0].OwnerID != "svc" {
		t.Fatalf("list = %+v, want the pending entry", got)
	}

	resp := acptransport.PermissionResponse{Outcome: acptransport.PermissionOutcomeSelected, SelectedOptionID: "allow-once"}
	if err := b.resolve(pending.info.RequestID, resp); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := <-pending.decision; got != resp {
		t.Fatalf("decision = %+v, want %+v", got, resp)
	}
	if err := b.resolve(pending.info.RequestID, resp); !errors.Is(err, ErrPermissionNotFound) {
		t.Fatalf("second resolve error = %v, want ErrPermissionNotFound", err)
	}
	if got := b.list(); len(got) != 0 {
		t.Fatalf("list after resolve = %+v, want empty", got)
	}
}

func TestManagerResolvePermissionValidatesDecision(t *testing.T) {
	m := newTestManager()
	pending, err := m.permissions.create("svc", "s1", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	cases := []struct {
		name     string
		decision PermissionDecision
		wantErr  string
	}{
		{"missing request id", PermissionDecision{Outcome: "cancelled"}, "request_id is required"},
		{"unsupported outcome", PermissionDecision{RequestID: pending.info.RequestID, Outcome: "approved"}, "unsupported outcome"},
		{"selected without option", PermissionDecision{RequestID: pending.info.RequestID, Outcome: "selected"}, "option_id is required"},
		{"unknown request", PermissionDecision{RequestID: "perm-missing", Outcome: "cancelled"}, "not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := m.ResolvePermission(tc.decision)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}

	if err := m.ResolvePermission(PermissionDecision{RequestID: pending.info.RequestID, Outcome: "selected", OptionID: "allow-once"}); err != nil {
		t.Fatalf("valid decision: %v", err)
	}
	got := <-pending.decision
	if got.Outcome != acptransport.PermissionOutcomeSelected || got.SelectedOptionID != "allow-once" {
		t.Fatalf("decision = %+v, want selected allow-once", got)
	}
}

func interactiveInstance(broker *permissionBroker) *instance {
	return &instance{
		cfg:         Config{OwnerID: "svc", PermissionMode: "interactive"},
		sessionID:   "s1",
		agent:       stubAgent{},
		permissions: broker,
	}
}

func TestInteractivePermissionResolvesThroughBroker(t *testing.T) {
	broker := newPermissionBroker()
	inst := interactiveInstance(broker)

	var emitted []TurnEvent
	inst.setPermissionTurn(t.Context(), func(ev TurnEvent) error {
		emitted = append(emitted, ev)
		return nil
	})

	params := json.RawMessage(`{"sessionId":"s1","options":[{"id":"allow-once","kind":"allow_once"}]}`)
	got := make(chan acptransport.PermissionResponse, 1)
	go func() { got <- inst.interactivePermission(context.Background(), params) }()

	// Wait for the pending entry, then answer it like the decision endpoint.
	var requestID string
	deadline := time.Now().Add(5 * time.Second)
	for requestID == "" {
		if pending := broker.list(); len(pending) == 1 {
			requestID = pending[0].RequestID
		} else if time.Now().After(deadline) {
			t.Fatal("permission request never registered with the broker")
		} else {
			time.Sleep(time.Millisecond)
		}
	}
	if err := broker.resolve(requestID, acptransport.PermissionResponse{Outcome: "selected", SelectedOptionID: "allow-once"}); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	resp := <-got
	if resp.Outcome != "selected" || resp.SelectedOptionID != "allow-once" {
		t.Fatalf("response = %+v, want selected allow-once", resp)
	}
	if len(emitted) != 1 || emitted[0].Event != "permission" || emitted[0].RequestID != requestID || len(emitted[0].Data) == 0 {
		t.Fatalf("emitted = %+v, want one permission event carrying the request id and raw params", emitted)
	}
	if got := broker.list(); len(got) != 0 {
		t.Fatalf("pending after resolution = %+v, want empty", got)
	}
}

func TestInteractivePermissionFailsClosedWithoutTurnClient(t *testing.T) {
	inst := interactiveInstance(newPermissionBroker())
	// No turn sink registered: there is nobody to ask.
	resp := inst.interactivePermission(context.Background(), json.RawMessage(`{"sessionId":"s1"}`))
	if resp.Outcome != acptransport.PermissionOutcomeCancelled {
		t.Fatalf("outcome = %q, want cancelled", resp.Outcome)
	}
}

func TestInteractivePermissionFailsClosedOnTimeout(t *testing.T) {
	broker := newPermissionBroker()
	inst := interactiveInstance(broker)
	inst.setPermissionTurn(t.Context(), func(TurnEvent) error { return nil })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	resp := inst.interactivePermission(ctx, json.RawMessage(`{"sessionId":"s1"}`))
	if resp.Outcome != acptransport.PermissionOutcomeCancelled {
		t.Fatalf("outcome = %q, want cancelled", resp.Outcome)
	}
	if got := broker.list(); len(got) != 0 {
		t.Fatalf("pending after timeout = %+v, want empty (entry must be removed)", got)
	}
}

func TestPermissionFuncUsesConfiguredDecisionForNonInteractiveModes(t *testing.T) {
	params := json.RawMessage(`{"sessionId":"s1","options":[{"optionId":"reject","kind":"reject_once","name":"Do not allow"},{"optionId":" allow-once ","kind":"allow_once","name":"Allow once"}]}`)

	deny := &instance{cfg: Config{PermissionMode: "deny"}}
	if deny.permissionFunc() != nil {
		t.Fatal("deny must use the transport's fail-closed default")
	}

	auto := &instance{cfg: Config{PermissionMode: "auto_approve"}, sessionID: "s1"}
	if resp := auto.permissionFunc()(t.Context(), params); resp.Outcome != acptransport.PermissionOutcomeCancelled {
		t.Fatalf("auto_approve without a turn client returned %+v", resp)
	}
	auto.setPermissionTurn(t.Context(), func(TurnEvent) error { return nil })
	if resp := auto.permissionFunc()(context.Background(), params); resp.Outcome != acptransport.PermissionOutcomeSelected || resp.SelectedOptionID != " allow-once " {
		t.Fatalf("auto_approve response = %+v, want selected allow-once", resp)
	}
	denied := json.RawMessage(`{"sessionId":"s1","options":[{"optionId":"reject","kind":"reject_once","name":"Do not allow"}]}`)
	if resp := auto.permissionFunc()(t.Context(), denied); resp.Outcome != acptransport.PermissionOutcomeCancelled {
		t.Fatalf("auto_approve selected a rejection option: %+v", resp)
	}
}

func TestPermissionIsScopedToLiveSessionTurn(t *testing.T) {
	broker := newPermissionBroker()
	inst := interactiveInstance(broker)
	turn, cancelTurn := context.WithCancel(t.Context())
	defer cancelTurn()
	requested := make(chan TurnEvent, 1)
	inst.setPermissionTurn(turn, func(ev TurnEvent) error { requested <- ev; return nil })
	wrongSession := json.RawMessage(`{"sessionId":"other","options":[{"optionId":"allow","kind":"allow_once"}]}`)
	if resp := inst.interactivePermission(t.Context(), wrongSession); resp.Outcome != acptransport.PermissionOutcomeCancelled || len(requested) != 0 {
		t.Fatalf("unexpected permission for another session: %+v", resp)
	}

	params := json.RawMessage(`{"sessionId":"s1","options":[{"optionId":"allow","kind":"allow_once"}]}`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got := make(chan acptransport.PermissionResponse, 1)
	go func() { got <- inst.interactivePermission(ctx, params) }()
	select {
	case <-requested:
	case <-ctx.Done():
		t.Fatal("permission was not requested")
	}
	cancelTurn()
	select {
	case resp := <-got:
		if resp.Outcome != acptransport.PermissionOutcomeCancelled || len(broker.list()) != 0 {
			t.Fatalf("permission survived turn cancellation: %+v", resp)
		}
	case <-ctx.Done():
		t.Fatal("permission blocked after turn cancellation")
	}
	inst.cfg.PermissionMode = "auto_approve"
	if resp := inst.permissionFunc()(t.Context(), params); resp.Outcome != acptransport.PermissionOutcomeCancelled {
		t.Fatalf("ended turn auto-approved a permission: %+v", resp)
	}
}

func TestPromptFencesLatePermissionDelivery(t *testing.T) {
	inst := interactiveInstance(newPermissionBroker())
	inst.agent = stubAgent{}
	inst.t = &scriptedTransport{promptResult: json.RawMessage(`{"stopReason":"end_turn"}`)}
	var captured EventSink
	_, err := inst.prompt(t.Context(), TurnRequest{Input: "hi"}, func(ev TurnEvent) error {
		if ev.Event == "permission" {
			t.Fatal("permission delivered after prompt returned")
		}
		_, captured = inst.permissionTurn()
		return nil
	})
	if err != nil || captured == nil {
		t.Fatalf("prompt: %v, captured=%v", err, captured != nil)
	}
	if err := captured(TurnEvent{Event: "permission"}); err != context.Canceled {
		t.Fatalf("late permission error: %v", err)
	}
}
