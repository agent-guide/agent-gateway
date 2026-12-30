package runtimebackend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
)

type scopedACPRuntime struct {
	requests  []acpsession.TurnRequest
	decisions int
}

func (r *scopedACPRuntime) ServeConfiguredTurn(_ context.Context, _ string, _ acpsession.Config, req acpsession.TurnRequest, emit acpsession.EventSink) error {
	r.requests = append(r.requests, req)
	id := "session-" + req.ThreadID
	if err := emit(acpsession.TurnEvent{Event: agentexecution.EventSession, SessionID: id}); err != nil {
		return err
	}
	return emit(acpsession.TurnEvent{Event: agentexecution.EventPermission, SessionID: id, RequestID: "pending-" + req.RunID,
		Data: json.RawMessage(`{"options":[{"optionId":"allow-once","kind":"allow_once"}]}`)})
}
func (r *scopedACPRuntime) ResolvePermission(acpsession.PermissionDecision) error {
	r.decisions++
	return nil
}

func TestACPClientScopesGuardNativeSessionsAndPermissions(t *testing.T) {
	native := &scopedACPRuntime{}
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(t.Context()) })
	backend := NewACPBackend(native, RuntimeControls{Permissions: broker})
	a := agentpkg.Agent{ID: "agent", Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: inlineACPRuntime(acpsession.Config{Launcher: "opencode", CWD: "/workspace", PermissionMode: "interactive"})}}
	backend.RefreshRuntimeConfigs(t.Context(), []agentpkg.Agent{a})
	client := func(key, route string) context.Context {
		return usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{VirtualKeyID: key, RouteID: route})
	}
	one, two := client("key-one", "route"), client("key-two", "route")
	sessions := []string{}
	turn := func(ctx context.Context, session string, number int) error {
		return backend.ServeTurn(ctx, a, agentexecution.TurnRequest{RunID: fmt.Sprintf("run-%032d", number), Input: "test", SessionID: session,
			Options: agentexecution.TurnOptions{Runtime: json.RawMessage(`{"thread_id":"same-thread"}`)}}, func(ev agentexecution.TurnEvent) error {
			if ev.Event == agentexecution.EventSession {
				sessions = append(sessions, ev.SessionID)
			}
			if ev.Event == agentexecution.EventPermission {
				other := two
				if ctx == two {
					other = one
				}
				decision := agentexecution.PermissionDecision{RequestID: ev.RequestID, Outcome: "selected", OptionID: "allow-once"}
				if err := backend.ResolvePermission(other, a, decision); !errors.Is(err, agentexecution.ErrPermissionNotFound) {
					t.Fatalf("foreign permission: %v", err)
				}
				if err := backend.ResolvePermission(ctx, a, decision); err != nil {
					t.Fatalf("own permission: %v", err)
				}
			}
			return nil
		})
	}
	if err := turn(one, "", 1); err != nil {
		t.Fatal(err)
	}
	if err := turn(two, "", 2); err != nil {
		t.Fatal(err)
	}
	if native.requests[0].ClientScope == "" || native.requests[0].ClientScope == native.requests[1].ClientScope {
		t.Fatal("missing trusted ACP client isolation")
	}
	if sessions[0] == sessions[1] || native.requests[0].ThreadID == "same-thread" {
		t.Fatal("client threads were not isolated")
	}
	if err := turn(two, sessions[0], 3); !errors.Is(err, agentexecution.ErrSessionNotFound) {
		t.Fatalf("foreign resume: %v", err)
	}
	if len(native.requests) != 2 {
		t.Fatal("foreign resume reached native runtime")
	}
	if err := turn(one, sessions[0], 4); err != nil {
		t.Fatal(err)
	}
	if sessions[2] != sessions[0] {
		t.Fatal("same-client thread continuity lost")
	}
	listed, err := backend.ListSessions(one, a, agentexecution.ListSessionsRequest{})
	if err != nil || len(listed.Sessions) != 1 || listed.Sessions[0].SessionID != sessions[0] {
		t.Fatalf("list leaked: %+v %v", listed, err)
	}
	if _, err := backend.LoadTranscript(two, a, agentexecution.TranscriptRequest{SessionID: sessions[0]}); !errors.Is(err, agentexecution.ErrSessionNotFound) {
		t.Fatalf("foreign transcript: %v", err)
	}
	if err := turn(client("key-one", "other-route"), sessions[0], 5); !errors.Is(err, agentexecution.ErrSessionNotFound) {
		t.Fatalf("foreign route: %v", err)
	}
	if native.decisions != 3 {
		t.Fatalf("decisions = %d", native.decisions)
	}
	launchers := launcher.DefaultLaunchers()
	launchers["opencode"] = launcher.Launcher{Command: "opencode-next", Args: []string{"acp"}}
	if cleanup := backend.prepareRuntimeConfigs(t.Context(), []agentpkg.Agent{a}, launchers)(); cleanup != nil {
		cleanup(t.Context())
	}
	if err := turn(one, sessions[0], 6); !errors.Is(err, agentexecution.ErrSessionNotFound) {
		t.Fatalf("launcher update accepted an old session: %v", err)
	}
	if err := turn(one, "", 7); err != nil {
		t.Fatalf("new session after launcher update: %v", err)
	}
	backend.RefreshRuntimeConfigs(t.Context(), []agentpkg.Agent{a})
	if err := turn(one, sessions[3], 8); err != nil {
		t.Fatalf("unchanged launcher lost an owned session: %v", err)
	}
	if cleanup := backend.prepareRuntimeConfigs(t.Context(), []agentpkg.Agent{a}, launcher.DefaultLaunchers())(); cleanup != nil {
		cleanup(t.Context())
	}
	if err := turn(one, sessions[0], 9); !errors.Is(err, agentexecution.ErrSessionNotFound) {
		t.Fatalf("restoring launcher settings revived a retired session: %v", err)
	}
	a.Runtime.ACP.CWD = "/other"
	if err := turn(one, sessions[0], 10); !errors.Is(err, agentexecution.ErrSessionNotFound) {
		t.Fatalf("changed runtime accepted old session: %v", err)
	}
}

func (r *scopedACPRuntime) ListConfiguredSessions(_ context.Context, _ string, _ acpsession.Config, req acpsession.ListSessionsRequest) (acpsession.ListSessionsResponse, error) {
	seen := map[string]bool{}
	out := acpsession.ListSessionsResponse{NextCursor: req.Cursor}
	for _, request := range r.requests {
		id := "session-" + request.ThreadID
		if !seen[id] {
			seen[id] = true
			out.Sessions = append(out.Sessions, acpsession.SessionInfo{SessionID: id, CWD: "/workspace", Title: "retained metadata"})
		}
	}
	return out, nil
}
func TestACPScopedSessionListingRetainsPaginationAndMetadata(t *testing.T) {
	native := &scopedACPRuntime{}
	backend := NewACPBackend(native)
	a := agentpkg.Agent{ID: "agent", Runtime: agentpkg.Runtime{Type: "acp", ACP: inlineACPRuntime(acpsession.Config{Launcher: "opencode", CWD: "/workspace"})}}
	backend.RefreshRuntimeConfigs(t.Context(), []agentpkg.Agent{a})
	ctx := usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{RouteID: "route", VirtualKeyID: "key"})
	if err := backend.ServeTurn(ctx, a, agentexecution.TurnRequest{Input: "hello", Options: agentexecution.TurnOptions{Runtime: json.RawMessage(`{"thread_id":"thread"}`)}}, func(agentexecution.TurnEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	result, err := backend.ListSessions(ctx, a, agentexecution.ListSessionsRequest{CWD: "/workspace", Cursor: "native-page"})
	if err != nil || result.NextCursor != "native-page" || len(result.Sessions) != 1 || result.Sessions[0].Title != "retained metadata" || result.Sessions[0].CWD != "/workspace" {
		t.Fatalf("lost native list contract: %+v %v", result, err)
	}
}
func TestACPSessionOwnershipEvictionDoesNotGrantForeignAccess(t *testing.T) {
	scopes := acpClientScopes{}
	for i := 0; i <= acpSessionOwnerCap; i++ {
		if err := scopes.rememberSession(acpSessionKey{"agent", fmt.Sprint(i), 1}, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	if scopes.ownsSession(acpSessionKey{"agent", "0", 1}, "owner") || scopes.ownsSession(acpSessionKey{"agent", "0", 1}, "foreign") {
		t.Fatal("evicted ownership became authority")
	}
	if !scopes.ownsSession(acpSessionKey{"agent", fmt.Sprint(acpSessionOwnerCap), 1}, "owner") {
		t.Fatal("lost current owner")
	}
	if len(scopes.sessions) > acpSessionOwnerCap {
		t.Fatal("unbounded ownership")
	}
}

func TestACPTurnEndDrainsUnansweredPermissions(t *testing.T) {
	native := &scopedACPRuntime{}
	broker := agentexecution.NewPermissionBroker()
	defer broker.Close(t.Context())
	backend := NewACPBackend(native, RuntimeControls{Permissions: broker})
	a := agentpkg.Agent{ID: "agent", Runtime: agentpkg.Runtime{Type: "acp", ACP: &agentpkg.ACPRuntime{Launcher: "opencode", CWD: "/workspace", PermissionMode: "interactive"}}}
	backend.RefreshRuntimeConfigs(t.Context(), []agentpkg.Agent{a})
	req := agentexecution.TurnRequest{RunID: "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Input: "test", Options: agentexecution.TurnOptions{Runtime: json.RawMessage(`{"thread_id":"test"}`)}}
	err := backend.ServeTurn(t.Context(), a, req, func(ev agentexecution.TurnEvent) error {
		if ev.Event == agentexecution.EventPermission && len(broker.List(a.ID)) != 1 {
			t.Fatal("missing active permission")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := broker.List(a.ID); len(got) != 0 || len(backend.continuations) != 0 || native.decisions != 1 {
		t.Fatalf("after turn: pending=%v continuations=%d decisions=%d", got, len(backend.continuations), native.decisions)
	}
}

func TestACPClientScopeUsesEffectivePoolSettings(t *testing.T) {
	native := &scopedACPRuntime{}
	backend := NewACPBackend(native)
	backend.pool.DefaultIdleTTL = 45 * time.Second
	backend.pool.DefaultMaxInstances = 3
	a := agentpkg.Agent{ID: "agent", Runtime: agentpkg.Runtime{Type: "acp", ACP: &agentpkg.ACPRuntime{Launcher: "opencode", CWD: "/workspace"}}}
	ctx := usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{RouteID: "route", VirtualKeyID: "key"})
	turn := func(session string) error {
		return backend.ServeTurn(ctx, a, agentexecution.TurnRequest{Input: "hello", SessionID: session,
			Options: agentexecution.TurnOptions{Runtime: json.RawMessage(`{"thread_id":"thread"}`)}}, func(agentexecution.TurnEvent) error { return nil })
	}
	backend.RefreshRuntimeConfigs(ctx, []agentpkg.Agent{a})
	if err := turn(""); err != nil {
		t.Fatal(err)
	}
	if a.Runtime.ACP.IdleTTL != nil || a.Runtime.ACP.MaxInstances != 0 {
		t.Fatal("turn materialized defaults on the stored definition")
	}
	id := "session-" + native.requests[0].ThreadID
	ttl := backend.pool.DefaultIdleTTL
	a.Runtime.ACP.IdleTTL = &ttl
	a.Runtime.ACP.MaxInstances = backend.pool.DefaultMaxInstances
	backend.RefreshRuntimeConfigs(ctx, []agentpkg.Agent{a})
	list, err := backend.ListSessions(ctx, a, agentexecution.ListSessionsRequest{})
	if err != nil || len(list.Sessions) != 1 || list.Sessions[0].SessionID != id {
		t.Fatalf("equivalent pool settings hid the session: %+v, %v", list, err)
	}
	if err := turn(id); err != nil || native.requests[0].ThreadID != native.requests[1].ThreadID {
		t.Fatalf("equivalent pool settings lost the thread: %v", err)
	}
	ttl = 0
	backend.RefreshRuntimeConfigs(ctx, []agentpkg.Agent{a})
	if err := turn(id); !errors.Is(err, agentexecution.ErrSessionNotFound) {
		t.Fatalf("changed idle expiry retained the session: %v", err)
	}
}
