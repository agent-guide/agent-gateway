package mcp

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type closingClient struct {
	upstreamClient
	close func() error
}

func (c *closingClient) Close() error { return c.close() }

type missingSessionClient struct{ closingClient }

func (*missingSessionClient) CallTool(context.Context, *sdk.CallToolParams) (*sdk.CallToolResult, error) {
	return nil, sdk.ErrSessionMissing
}

func TestToolCallDoesNotReplaySessionWideError(t *testing.T) {
	engine := NewEngine(func(_ string, detach func()) bool {
		detach()
		return true
	})
	defer func() { <-engine.BeginClose() }()
	target := NewTarget("tools", Config{Transport: TransportStdio})
	engine.upstreamSessions[target.id] = &Session{
		configSignature: connectionSignature(target.config),
		lastUsedAt:      time.Now(),
		client:          &missingSessionClient{closingClient{close: func() error { return nil }}},
	}
	_, err := engine.CallTool(t.Context(), target, execution.ToolCall{Name: "write"})
	if !errors.Is(err, sdk.ErrSessionMissing) {
		t.Fatalf("tool call should return its session error without reconnecting, got %v", err)
	}
	if engine.lookupSession(target.id, connectionSignature(target.config)) != nil {
		t.Fatal("failed session remained cached")
	}
}

func TestExpiredSessionRetirementUsesAdmissionAuthorityAndClosesOutsideLock(t *testing.T) {
	var admission sync.Mutex
	active := 2
	engine := NewEngine(func(_ string, detach func()) bool {
		admission.Lock()
		defer admission.Unlock()
		if active > 1 {
			return false
		}
		detach()
		return true
	})
	closed := false
	sentinel := errors.New("session close failure")
	session := &Session{configSignature: "same", lastUsedAt: time.Now().Add(-2 * idleSessionTTL), client: &closingClient{close: func() error {
		if !admission.TryLock() {
			t.Error("network close ran under admission lock")
		} else {
			admission.Unlock()
		}
		closed = true
		return sentinel
	}}}
	engine.upstreamSessions["tools"] = session
	if got := engine.lookupSession("tools", "same"); got != session || closed {
		t.Fatal("retired a session owned by competing work")
	}
	active = 1
	// The first lookup touched the session; make it idle again.
	session.lastUsedAt = time.Now().Add(-2 * idleSessionTTL)
	if got := engine.lookupSession("tools", "same"); got != nil || !closed {
		t.Fatal("idle exclusive session was not retired")
	}
	<-engine.BeginClose()
	if !errors.Is(engine.CloseError(), sentinel) {
		t.Fatalf("lost close error: %v", engine.CloseError())
	}
}

func TestEngineShutdownRejectsLateSessionPublication(t *testing.T) {
	engine := NewEngine(nil)
	<-engine.BeginClose()
	sentinel := errors.New("late close failure")
	closed := false
	session := &Session{client: &closingClient{close: func() error { closed = true; return sentinel }}}
	if engine.publishSession("late", session) {
		t.Fatal("published a session after close")
	}
	if !closed || !errors.Is(engine.CloseError(), sentinel) {
		t.Fatalf("late resource was not closed with inspectable error: %v", engine.CloseError())
	}
	if got := engine.beginGatewaySession("late", "stdio"); got != nil {
		t.Fatal("published inspection state after close")
	}
}

func TestMCPOnlyOperationsRejectMissingTarget(t *testing.T) {
	engine := NewEngine(nil)
	defer func() { <-engine.BeginClose() }()
	_, err := engine.ListResourcesPage(t.Context(), nil, "")
	var callErr *execution.CallError
	if !errors.As(err, &callErr) || callErr.Category != "unsupported_capability" {
		t.Fatalf("expected unsupported capability: %v", err)
	}
}

func (*closingClient) ID() string { return "mock-upstream" }

func TestSessionStartupHasOneCleanupOwner(t *testing.T) {
	for _, mode := range []string{"connect_failure", "caller_cancel", "publication_rejected", "success"} {
		t.Run(mode, func(t *testing.T) {
			engine := NewEngine(nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var lifetime context.Context
			closes := 0
			candidate := &closingClient{close: func() error { closes++; return nil }}
			connect := func(_ context.Context, sessionCtx context.Context, _ *progressReceivers) (upstreamClient, error) {
				lifetime = sessionCtx
				switch mode {
				case "connect_failure":
					// The SDK closes its own resources when Connect fails.
					return nil, errors.New("connect failed")
				case "caller_cancel":
					cancel()
				case "publication_rejected":
					engine.stateMu.Lock()
					engine.closed = true
					engine.stateMu.Unlock()
				}
				return candidate, nil
			}
			_, err := engine.initializeSession(ctx, "tools", "stdio", "signature", connect)
			if mode == "success" {
				if err != nil || closes != 0 {
					t.Fatalf("successful session closed: %v, closes=%d", err, closes)
				}
				cancel()
				if lifetime.Err() != nil {
					t.Fatal("caller cancellation closed an accepted session")
				}
			} else if err == nil {
				t.Fatal("failed startup returned no error")
			}
			if mode == "caller_cancel" || mode == "connect_failure" {
				if view := engine.GetGatewaySession("tools"); view == nil || view.State != SessionStateError {
					t.Fatalf("failed startup session view = %+v", view)
				}
			}
			<-engine.BeginClose()
			wantCloses := 1
			if mode == "connect_failure" {
				wantCloses = 0
			}
			if closes != wantCloses {
				t.Fatalf("cleanup ran %d times, want %d", closes, wantCloses)
			}
			if lifetime.Err() == nil {
				t.Fatal("session lifetime not cancelled")
			}
		})
	}
}
