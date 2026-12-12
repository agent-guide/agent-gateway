package builtin

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/cloudwego/eino/schema"
)

// Reusing an existing session while the agent is at the session cap must never
// evict the reused session (which used to lose its history silently: the
// pre-lookup cap sweep evicted the oldest idle session, recreated it with the
// same id, and the turn continued on an empty history) nor any neighbor.
func TestSessionReuseAtCapKeepsHistory(t *testing.T) {
	host := NewHost(Config{})
	ctx := context.Background()

	h, _, err := host.beginSession(ctx, "triage", "first", "", DefinitionVersion{}, 0)
	if err != nil {
		t.Fatalf("begin(first) error = %v", err)
	}
	h.commit([]*schema.Message{schema.UserMessage("hello"), schema.AssistantMessage("hi", nil)})
	h.release()

	// Fill the agent to the cap; "first" is now the oldest idle session.
	for i := 1; i < maxSessionsPerAgent; i++ {
		h, _, err := host.beginSession(ctx, "triage", fmt.Sprintf("filler-%03d", i), "", DefinitionVersion{}, 0)
		if err != nil {
			t.Fatalf("begin(filler %d) error = %v", i, err)
		}
		h.release()
	}
	if got := host.sessions.sessionCount("triage"); got != maxSessionsPerAgent {
		t.Fatalf("sessionCount = %d, want %d", got, maxSessionsPerAgent)
	}

	// A disconnected caller must not evict the oldest session before
	// construction notices the cancellation.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	err = host.ServeDefinition(cancelled, testAgent("triage"), TurnRequest{SessionID: "abandoned", Input: "ignored"}, (&collectedEvents{}).sink)
	if !errors.Is(err, context.Canceled) || host.sessions.agents["triage"]["abandoned"] != nil {
		t.Fatalf("cancelled turn reserved a session or returned the wrong error: %v", err)
	}

	h2, history, err := host.beginSession(ctx, "triage", "first", "", DefinitionVersion{}, 0)
	if err != nil {
		t.Fatalf("begin(first) at cap error = %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("history = %d messages, want 2 (reuse at cap must not drop the session)", len(history))
	}
	h2.release()
	if got := host.sessions.sessionCount("triage"); got != maxSessionsPerAgent {
		t.Fatalf("sessionCount after reuse = %d, want %d (reuse must not evict a neighbor)", got, maxSessionsPerAgent)
	}

	// A genuinely new session at the cap still evicts exactly one idle session.
	h3, _, err := host.beginSession(ctx, "triage", "brand-new", "", DefinitionVersion{}, 0)
	if err != nil {
		t.Fatalf("begin(brand-new) at cap error = %v", err)
	}
	h3.release()
	if got := host.sessions.sessionCount("triage"); got != maxSessionsPerAgent {
		t.Fatalf("sessionCount after create = %d, want %d", got, maxSessionsPerAgent)
	}
}

func TestPendingPermissionSessionIsNotEvictedAtCap(t *testing.T) {
	host := NewHost(Config{})
	ctx := context.Background()

	h, _, err := host.beginSession(ctx, "triage", "pending", "", DefinitionVersion{}, 0)
	if err != nil {
		t.Fatalf("begin(pending) error = %v", err)
	}
	h.commit([]*schema.Message{schema.UserMessage("remember me")})
	h.pin("request")
	h.release()

	for i := 1; i < maxSessionsPerAgent; i++ {
		h, _, err := host.beginSession(ctx, "triage", fmt.Sprintf("filler-%03d", i), "", DefinitionVersion{}, 0)
		if err != nil {
			t.Fatalf("begin(filler %d) error = %v", i, err)
		}
		h.release()
	}

	// Creating another session at the cap must evict an ordinary idle session,
	// never the suspended permission session.
	h, _, err = host.beginSession(ctx, "triage", "brand-new", "", DefinitionVersion{}, 0)
	if err != nil {
		t.Fatalf("begin(brand-new) error = %v", err)
	}
	h.release()

	h, history, err := host.beginSession(ctx, "triage", "pending", "", DefinitionVersion{}, 0)
	if err != nil {
		t.Fatalf("begin(pending) after cap eviction error = %v", err)
	}
	defer h.release()
	if len(history) != 1 || history[0].Content != "remember me" {
		t.Fatalf("pending history = %+v, want the pinned session history", history)
	}
}
