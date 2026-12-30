package session

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpclient "github.com/agent-guide/agent-gateway/pkg/acp/client"
	acptransport "github.com/agent-guide/agent-gateway/pkg/acp/transport"
)

const fakePoolAgent = "fake-pool"

var fakeOpenCount int32

var fakePoolFactory = func(acpclient.OpenRequest) (acpclient.Agent, error) {
	return &fakePoolAgentImpl{}, nil
}

type fakePoolAgentImpl struct{}

func (a *fakePoolAgentImpl) Name() string { return fakePoolAgent }

func (a *fakePoolAgentImpl) Open(context.Context, acptransport.Handlers) (acptransport.Transport, error) {
	atomic.AddInt32(&fakeOpenCount, 1)
	return newFakePoolTransport(), nil
}

func (a *fakePoolAgentImpl) InitializeParams() map[string]any        { return map[string]any{} }
func (a *fakePoolAgentImpl) SessionNewParams() map[string]any        { return map[string]any{} }
func (a *fakePoolAgentImpl) SessionLoadParams(string) map[string]any { return map[string]any{} }

func (a *fakePoolAgentImpl) SessionListParams(string) map[string]any {
	return map[string]any{}
}

func (a *fakePoolAgentImpl) PromptParams(string, string) map[string]any {
	return map[string]any{}
}

func (a *fakePoolAgentImpl) Cancel(context.Context, acptransport.Transport, string) error { return nil }

type fakePoolTransport struct {
	mu    sync.Mutex
	alive bool
}

func newFakePoolTransport() *fakePoolTransport { return &fakePoolTransport{alive: true} }

func (f *fakePoolTransport) Request(_ context.Context, method string, _ any) (json.RawMessage, error) {
	if method == "initialize" {
		return json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`), nil
	}
	if method == "session/new" {
		return json.RawMessage(`{"sessionId":"sess-1","configOptions":[{"id":"engine","type":"select","category":"model"}]}`), nil
	}
	return json.RawMessage(`{}`), nil
}

func (f *fakePoolTransport) Notify(context.Context, string, any) error { return nil }

func (f *fakePoolTransport) Updates(int) (<-chan acptransport.Message, <-chan struct{}, func() error) {
	ch := make(chan acptransport.Message, 8)
	var once sync.Once
	return ch, nil, func() error { once.Do(func() { close(ch) }); return nil }
}

func (f *fakePoolTransport) Alive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.alive
}

func (f *fakePoolTransport) Close() error {
	f.kill()
	return nil
}

// kill simulates the agent process exiting without an explicit Close.
func (f *fakePoolTransport) kill() {
	f.mu.Lock()
	f.alive = false
	f.mu.Unlock()
}

func newTestManager() *Manager {
	return &Manager{
		active:      NewActivityTracker(),
		permissions: newPermissionBroker(),
		runs:        newActiveRunRegistry(),
		instances:   map[string]*managedInstance{},
		done:        make(chan struct{}),
	}
}

func testRuntimeConfig(t *testing.T) Config {
	t.Helper()
	return Config{OwnerID: "svc", Launcher: fakePoolAgent, factory: fakePoolFactory, CWD: t.TempDir()}
}

func transportOf(t *testing.T, inst *instance) *fakePoolTransport {
	t.Helper()
	tr, ok := inst.t.(*fakePoolTransport)
	if !ok {
		t.Fatalf("instance transport is %T, want *fakePoolTransport", inst.t)
	}
	return tr
}

func TestClosedManagerRejectsLateLauncherPublication(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	cfg.factory = func(acpclient.OpenRequest) (acpclient.Agent, error) {
		t.Fatal("closed manager attempted to open an ACP process")
		return nil, nil
	}
	fingerprint, err := cfg.Fingerprint(cfg.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	m.RetireOwner(cfg.OwnerID, fingerprint)
	if len(m.owners) != 0 {
		t.Fatal("late publication repopulated the closed manager")
	}
	err = m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, TurnRequest{ThreadID: "t1", Input: "hi"}, func(TurnEvent) error { return nil })
	if !errors.Is(err, ErrRuntimeConfigRetired) {
		t.Fatalf("turn on closed manager: %v", err)
	}
}

func TestResolveInstanceReusesLiveInstance(t *testing.T) {
	atomic.StoreInt32(&fakeOpenCount, 0)
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	first, err := m.resolveInstance(ctx, "scope-a", cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("first resolveInstance: %v", err)
	}
	second, err := m.resolveInstance(ctx, "scope-a", cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("second resolveInstance: %v", err)
	}
	if first != second {
		t.Fatal("expected the live instance to be reused")
	}
	if got := atomic.LoadInt32(&fakeOpenCount); got != 1 {
		t.Fatalf("agent opened %d times, want 1", got)
	}
}

func TestResolveInstanceEnforcesRuntimeMaxInstances(t *testing.T) {
	atomic.StoreInt32(&fakeOpenCount, 0)
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	cfg.MaxInstances = 1
	ctx := context.Background()

	firstScope := buildScope(cfg.OwnerID, cfg.CWD, "t1", "", "")
	if _, err := m.resolveInstance(ctx, firstScope, cfg, TurnRequest{ThreadID: "t1", Input: "hi"}); err != nil {
		t.Fatalf("first resolveInstance: %v", err)
	}

	secondScope := buildScope(cfg.OwnerID, cfg.CWD, "t2", "", "")
	_, err := m.resolveInstance(ctx, secondScope, cfg, TurnRequest{ThreadID: "t2", Input: "hi"})
	if !errors.Is(err, ErrCapacityExceeded) {
		t.Fatalf("second resolveInstance error = %v, want ErrCapacityExceeded", err)
	}
	m.mu.Lock()
	_, secondPresent := m.instances[secondScope]
	m.mu.Unlock()
	if secondPresent {
		t.Fatal("capacity-rejected instance was stored in the pool")
	}
	if got := atomic.LoadInt32(&fakeOpenCount); got != 1 {
		t.Fatalf("agent opened %d times, want 1", got)
	}
}

func TestResolveInstanceFreshSessionReplacesInstance(t *testing.T) {
	atomic.StoreInt32(&fakeOpenCount, 0)
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	first, err := m.resolveInstance(ctx, "scope-a", cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("first resolveInstance: %v", err)
	}
	firstTransport := transportOf(t, first)

	second, err := m.resolveInstance(ctx, "scope-a", cfg, TurnRequest{ThreadID: "t1", Input: "hi", FreshSession: true})
	if err != nil {
		t.Fatalf("fresh resolveInstance: %v", err)
	}
	if first == second {
		t.Fatal("fresh_session must not reuse the pooled instance")
	}
	if firstTransport.Alive() {
		t.Fatal("evicted instance transport was not closed")
	}
	if got := atomic.LoadInt32(&fakeOpenCount); got != 2 {
		t.Fatalf("agent opened %d times, want 2", got)
	}
}

func TestResolveInstanceEvictsDeadInstance(t *testing.T) {
	atomic.StoreInt32(&fakeOpenCount, 0)
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	first, err := m.resolveInstance(ctx, "scope-a", cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("first resolveInstance: %v", err)
	}
	transportOf(t, first).kill()

	second, err := m.resolveInstance(ctx, "scope-a", cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("second resolveInstance: %v", err)
	}
	if first == second {
		t.Fatal("a dead instance must not be reused")
	}
	if got := atomic.LoadInt32(&fakeOpenCount); got != 2 {
		t.Fatalf("agent opened %d times, want 2", got)
	}
}

// The fake transport binds every new session to "sess-1", so a follow-up turn
// that echoes that id back must adopt the thread-scoped instance.
func TestResolveInstanceAdoptsSessionScopedInstance(t *testing.T) {
	atomic.StoreInt32(&fakeOpenCount, 0)
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	threadScope := buildScope(cfg.OwnerID, cfg.CWD, "t1", "", "")
	first, err := m.resolveInstance(ctx, threadScope, cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("first resolveInstance: %v", err)
	}
	if first.sessionID != "sess-1" {
		t.Fatalf("unexpected fake session id %q", first.sessionID)
	}

	sessionScope := buildScope(cfg.OwnerID, cfg.CWD, "t1", "sess-1", "")
	second, err := m.resolveInstance(ctx, sessionScope, cfg, TurnRequest{ThreadID: "t1", SessionID: "sess-1", Input: "hi"})
	if err != nil {
		t.Fatalf("session-addressed resolveInstance: %v", err)
	}
	if first != second {
		t.Fatal("session-addressed turn must adopt the thread-scoped instance")
	}
	if got := atomic.LoadInt32(&fakeOpenCount); got != 1 {
		t.Fatalf("agent opened %d times, want 1", got)
	}

	m.mu.Lock()
	_, oldPresent := m.instances[threadScope]
	_, newPresent := m.instances[sessionScope]
	m.mu.Unlock()
	if oldPresent || !newPresent {
		t.Fatalf("instance was not rebound: thread scope present=%v, session scope present=%v", oldPresent, newPresent)
	}
}

func TestResolveInstanceDoesNotAdoptMismatchedSession(t *testing.T) {
	atomic.StoreInt32(&fakeOpenCount, 0)
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	threadScope := buildScope(cfg.OwnerID, cfg.CWD, "t1", "", "")
	first, err := m.resolveInstance(ctx, threadScope, cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("first resolveInstance: %v", err)
	}

	otherScope := buildScope(cfg.OwnerID, cfg.CWD, "t1", "other-session", "")
	second, err := m.resolveInstance(ctx, otherScope, cfg, TurnRequest{ThreadID: "t1", SessionID: "other-session", Input: "hi"})
	if err != nil {
		t.Fatalf("second resolveInstance: %v", err)
	}
	if first == second {
		t.Fatal("an instance bound to a different session must not be adopted")
	}
	if got := atomic.LoadInt32(&fakeOpenCount); got != 2 {
		t.Fatalf("agent opened %d times, want 2", got)
	}
}

func TestResolveInstanceDoesNotAdoptActiveOrDeadInstance(t *testing.T) {
	atomic.StoreInt32(&fakeOpenCount, 0)
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	threadScope := buildScope(cfg.OwnerID, cfg.CWD, "t1", "", "")
	first, err := m.resolveInstance(ctx, threadScope, cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("first resolveInstance: %v", err)
	}

	sessionScope := buildScope(cfg.OwnerID, cfg.CWD, "t1", "sess-1", "")
	release, err := m.active.Begin(threadScope)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	busy, err := m.resolveInstance(ctx, sessionScope, cfg, TurnRequest{ThreadID: "t1", SessionID: "sess-1", Input: "hi"})
	if !errors.Is(err, ErrSessionBusy) || busy != nil || atomic.LoadInt32(&fakeOpenCount) != 1 {
		t.Fatalf("busy session: instance=%p err=%v opens=%d", busy, err, atomic.LoadInt32(&fakeOpenCount))
	}
	if _, err := m.active.Begin(threadScope); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("duplicate thread: %v", err)
	}
	release()

	transportOf(t, first).kill()
	dead, err := m.resolveInstance(ctx, sessionScope, cfg, TurnRequest{ThreadID: "t1", SessionID: "sess-1", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance with dead sibling: %v", err)
	}
	if dead == first {
		t.Fatal("a dead instance must not be adopted")
	}
}

func TestRebindLocked(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	if _, err := m.resolveInstance(ctx, "scope-a", cfg, TurnRequest{ThreadID: "t1", Input: "hi"}); err != nil {
		t.Fatalf("resolveInstance a: %v", err)
	}
	if _, err := m.resolveInstance(ctx, "scope-b", cfg, TurnRequest{ThreadID: "t1", Input: "hi"}); err != nil {
		t.Fatalf("resolveInstance b: %v", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rebindLocked("scope-a", "scope-a") {
		t.Fatal("rebinding a scope onto itself must be a no-op")
	}
	if m.rebindLocked("missing", "scope-c") {
		t.Fatal("rebinding an absent source must be a no-op")
	}
	if m.rebindLocked("scope-a", "scope-b") {
		t.Fatal("rebinding onto an occupied destination must be a no-op")
	}
	if !m.rebindLocked("scope-a", "scope-c") {
		t.Fatal("rebind to a free destination failed")
	}
	if _, present := m.instances["scope-a"]; present {
		t.Fatal("source scope still present after rebind")
	}
	if _, present := m.instances["scope-c"]; !present {
		t.Fatal("destination scope missing after rebind")
	}
}

func TestReapIdleClosesIdleInstance(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	inst, err := m.resolveInstance(ctx, "scope-idle", cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance: %v", err)
	}
	m.mu.Lock()
	m.instances["scope-idle"].idleTTL = time.Millisecond
	m.instances["scope-idle"].lastUsed = time.Now().UTC().Add(-time.Hour)
	m.mu.Unlock()

	m.reapIdle(time.Now().UTC())

	m.mu.Lock()
	_, present := m.instances["scope-idle"]
	m.mu.Unlock()
	if present {
		t.Fatal("idle instance was not reaped")
	}
	if transportOf(t, inst).Alive() {
		t.Fatal("reaped instance transport was not closed")
	}
}

func TestReapIdleSkipsActiveScope(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	if _, err := m.resolveInstance(ctx, "scope-busy", cfg, TurnRequest{ThreadID: "t1", Input: "hi"}); err != nil {
		t.Fatalf("resolveInstance: %v", err)
	}
	m.mu.Lock()
	m.instances["scope-busy"].idleTTL = time.Millisecond
	m.instances["scope-busy"].lastUsed = time.Now().UTC().Add(-time.Hour)
	m.mu.Unlock()

	release, err := m.active.Begin("scope-busy")
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer release()

	m.reapIdle(time.Now().UTC())

	m.mu.Lock()
	_, present := m.instances["scope-busy"]
	m.mu.Unlock()
	if !present {
		t.Fatal("an instance with an active turn must not be reaped")
	}
}

func TestManagerCloseTearsDownInstances(t *testing.T) {
	m := NewManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	inst, err := m.resolveInstance(ctx, "scope-a", cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance: %v", err)
	}

	m.Close()
	if transportOf(t, inst).Alive() {
		t.Fatal("Close did not tear down the pooled instance")
	}
	m.Close() // must be idempotent
}

func TestCloseThreadTearsDownMatchingInstances(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	keep, err := m.resolveInstance(ctx, buildScope("svc", cfg.CWD, "other", "", ""), cfg, TurnRequest{ThreadID: "other", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance keep: %v", err)
	}
	a, err := m.resolveInstance(ctx, buildScope("svc", cfg.CWD, "t1", "s1", ""), cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance a: %v", err)
	}
	b, err := m.resolveInstance(ctx, buildScope("svc", cfg.CWD, "t1", "s2", ""), cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance b: %v", err)
	}

	if closed := m.CloseThread("svc", "t1"); closed != 2 {
		t.Fatalf("CloseThread closed %d instances, want 2", closed)
	}
	if transportOf(t, a).Alive() || transportOf(t, b).Alive() {
		t.Fatal("thread instances were not torn down")
	}
	if !transportOf(t, keep).Alive() {
		t.Fatal("an instance from a different thread was torn down")
	}
}

func TestCloseOwnerTearsDownMatchingInstances(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()

	keepCfg := cfg
	keepCfg.OwnerID = "other"
	keep, err := m.resolveInstance(ctx, buildScope("other", keepCfg.CWD, "t1", "", ""), keepCfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance keep: %v", err)
	}
	a, err := m.resolveInstance(ctx, buildScope("svc", cfg.CWD, "t1", "s1", ""), cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance a: %v", err)
	}
	b, err := m.resolveInstance(ctx, buildScope("svc", cfg.CWD, "t2", "s2", ""), cfg, TurnRequest{ThreadID: "t2", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance b: %v", err)
	}

	if closed := m.CloseOwner("svc"); closed != 2 {
		t.Fatalf("CloseOwner closed %d instances, want 2", closed)
	}
	if transportOf(t, a).Alive() || transportOf(t, b).Alive() {
		t.Fatal("owner instances were not torn down")
	}
	if !transportOf(t, keep).Alive() {
		t.Fatal("an instance from a different owner was torn down")
	}
}

// Complete initialize, then stall on the first session operation.
type slowInitAgent struct {
	stubAgent
	transport *slowInitTransport
}

func (a slowInitAgent) Open(ctx context.Context, _ acptransport.Handlers) (acptransport.Transport, error) {
	a.transport.deadline, _ = ctx.Deadline()
	return a.transport, nil
}

type slowInitTransport struct {
	*fakePoolTransport
	deadline time.Time
}

func (s *slowInitTransport) Request(ctx context.Context, method string, _ any) (json.RawMessage, error) {
	if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(s.deadline) {
		return nil, errors.New("process open and " + method + " must share one deadline")
	}
	if method == "initialize" {
		return json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{}}}}`), nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestInitializeTimesOut(t *testing.T) {
	prev := initializeTimeout
	initializeTimeout = 100 * time.Millisecond
	defer func() { initializeTimeout = prev }()

	for _, operation := range []string{"session/new", "session/list", "session/load"} {
		t.Run(operation, func(t *testing.T) {
			m := cappedManager(t)
			cfg := testRuntimeConfig(t)
			tr := &slowInitTransport{fakePoolTransport: newFakePoolTransport()}
			cfg.factory = func(acpclient.OpenRequest) (acpclient.Agent, error) {
				return slowInitAgent{transport: tr}, nil
			}
			publishTestOwner(t, m, cfg)
			ctx := context.Background()
			var err error
			switch operation {
			case "session/new":
				_, err = m.resolveInstance(ctx, "scope", cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
			case "session/list":
				_, err = m.ListConfiguredSessions(ctx, cfg.OwnerID, cfg, ListSessionsRequest{})
			case "session/load":
				_, err = m.LoadConfiguredTranscript(ctx, cfg.OwnerID, cfg, TranscriptRequest{SessionID: "s"})
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected a session timeout, got %v", err)
			}
			if stats := m.PoolStats(); tr.Alive() || stats.Total() != 0 || stats.InitializeFailures != 0 {
				t.Fatalf("alive=%v stats=%+v", tr.Alive(), stats)
			}
		})
	}
}

func TestShouldReap(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name     string
		lastUsed time.Time
		idleTTL  time.Duration
		alive    bool
		active   bool
		retired  bool
		want     bool
	}{
		{"active is never reaped", now.Add(-time.Hour), time.Millisecond, true, true, false, false},
		{"dead is always reaped", now, 0, false, false, false, true},
		{"dead but active stays", now, 0, false, true, false, false},
		{"live idle disabled stays", now.Add(-time.Hour), 0, true, false, false, false},
		{"live within ttl stays", now, time.Hour, true, false, false, false},
		{"live beyond ttl reaped", now.Add(-2 * time.Hour), time.Hour, true, false, false, true},
		{"retired idle is reaped immediately", now, time.Hour, true, false, true, true},
		{"retired but active drains first", now, time.Hour, true, true, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldReap(now, tc.lastUsed, tc.idleTTL, tc.alive, tc.active, tc.retired); got != tc.want {
				t.Fatalf("shouldReap = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveInstanceEvictsStaleConfigFingerprint(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()
	scope := buildScope(cfg.OwnerID, cfg.CWD, "t1", "", "")
	first, err := m.resolveInstance(ctx, scope, cfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("first resolveInstance: %v", err)
	}
	changed := cfg
	changed.DefaultModel = "model-b"
	second, err := m.resolveInstance(ctx, scope, changed, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("second resolveInstance: %v", err)
	}
	if second == first {
		t.Fatal("stale-fingerprint instance was reused for a changed config")
	}
	if transportOf(t, first).Alive() {
		t.Fatal("stale instance was not torn down")
	}
	// Same config keeps reusing the fresh instance.
	third, err := m.resolveInstance(ctx, scope, changed, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("third resolveInstance: %v", err)
	}
	if third != second {
		t.Fatal("same-fingerprint instance was not reused")
	}
}

func TestConfiguredResolveRejectsRetiredOwnerFingerprint(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	oldFingerprint, err := configFingerprint(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.RetireOwner(cfg.OwnerID, oldFingerprint)
	oldScope := buildScope(cfg.OwnerID, cfg.CWD, "old", "", "")
	old, err := m.resolveInstanceForOwner(context.Background(), oldScope, cfg, TurnRequest{ThreadID: "old", Input: "hi"}, true)
	if err != nil {
		t.Fatalf("resolve current fingerprint: %v", err)
	}

	changed := cfg
	changed.DefaultModel = "model-b"
	newFingerprint, err := configFingerprint(changed)
	if err != nil {
		t.Fatal(err)
	}
	m.RetireOwner(cfg.OwnerID, newFingerprint)
	if transportOf(t, old).Alive() {
		t.Fatal("old idle instance survived owner fingerprint retirement")
	}
	staleScope := buildScope(cfg.OwnerID, cfg.CWD, "stale-after-retire", "", "")
	if _, err := m.resolveInstanceForOwner(context.Background(), staleScope, cfg, TurnRequest{ThreadID: "stale-after-retire", Input: "hi"}, true); !errors.Is(err, ErrRuntimeConfigRetired) {
		t.Fatalf("stale configured resolve error = %v, want ErrRuntimeConfigRetired", err)
	}
	freshScope := buildScope(cfg.OwnerID, cfg.CWD, "fresh", "", "")
	if _, err := m.resolveInstanceForOwner(context.Background(), freshScope, changed, TurnRequest{ThreadID: "fresh", Input: "hi"}, true); err != nil {
		t.Fatalf("resolve replacement fingerprint: %v", err)
	}

	m.RetireOwner(cfg.OwnerID, "")
	m.mu.Lock()
	_, retained := m.owners[cfg.OwnerID]
	m.mu.Unlock()
	if retained {
		t.Fatal("retire-all retained an empty owner fingerprint entry")
	}
	removedScope := buildScope(cfg.OwnerID, cfg.CWD, "removed", "", "")
	if _, err := m.resolveInstanceForOwner(context.Background(), removedScope, changed, TurnRequest{ThreadID: "removed", Input: "hi"}, true); !errors.Is(err, ErrRuntimeConfigRetired) {
		t.Fatalf("removed owner resolve error = %v, want ErrRuntimeConfigRetired", err)
	}
}

func TestRetireOwnerClosesIdleAndDrainsActive(t *testing.T) {
	m := newTestManager()
	cfg := testRuntimeConfig(t)
	ctx := context.Background()
	idleScope := buildScope(cfg.OwnerID, cfg.CWD, "idle", "", "")
	activeScope := buildScope(cfg.OwnerID, cfg.CWD, "active", "", "")
	otherCfg := testRuntimeConfig(t)
	otherCfg.OwnerID = "other"
	otherScope := buildScope(otherCfg.OwnerID, otherCfg.CWD, "t1", "", "")

	idle, err := m.resolveInstance(ctx, idleScope, cfg, TurnRequest{ThreadID: "idle", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance idle: %v", err)
	}
	active, err := m.resolveInstance(ctx, activeScope, cfg, TurnRequest{ThreadID: "active", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance active: %v", err)
	}
	other, err := m.resolveInstance(ctx, otherScope, otherCfg, TurnRequest{ThreadID: "t1", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance other: %v", err)
	}
	release, err := m.active.Begin(activeScope)
	if err != nil {
		t.Fatalf("Begin active scope: %v", err)
	}

	changed := cfg
	changed.DefaultModel = "model-b"
	keep, err := configFingerprint(changed)
	if err != nil {
		t.Fatal(err)
	}
	if n := m.RetireOwner(cfg.OwnerID, keep); n != 2 {
		t.Fatalf("RetireOwner = %d, want 2 (one closed, one marked)", n)
	}
	if transportOf(t, idle).Alive() {
		t.Fatal("idle stale instance was not closed")
	}
	if !transportOf(t, active).Alive() {
		t.Fatal("active instance was killed instead of draining")
	}
	if !transportOf(t, other).Alive() {
		t.Fatal("unrelated owner instance was retired")
	}
	// The retired active instance accepts no new turns even on its own scope.
	replacement, err := m.resolveInstance(ctx, idleScope, cfg, TurnRequest{ThreadID: "idle", Input: "hi"})
	if err != nil {
		t.Fatalf("resolveInstance replacement: %v", err)
	}
	if replacement == idle {
		t.Fatal("retired instance was reused")
	}
	// Once the in-flight turn drains, the janitor reaps the retired instance
	// immediately, ignoring idle TTL.
	release()
	m.reapIdle(time.Now().UTC())
	if transportOf(t, active).Alive() {
		t.Fatal("drained retired instance was not reaped")
	}
	if !transportOf(t, other).Alive() {
		t.Fatal("reap touched an unrelated owner instance")
	}
}

func TestFreshTurnDoesNotRedirectExplicitSession(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	cfg.Normalize()
	turn := func(id string, fresh bool) string {
		t.Helper()
		var sessionID string
		req := TurnRequest{ThreadID: "thread", SessionID: id, FreshSession: fresh, Input: "hi"}
		err := m.serveTurn(t.Context(), cfg, req, func(ev TurnEvent) error {
			if ev.Event == "session" {
				sessionID = ev.SessionID
			}
			return nil
		}, false)
		if err != nil {
			t.Fatal(err)
		}
		return sessionID
	}
	if got := turn("previous", false); got != "previous" {
		t.Fatalf("loaded %q", got)
	}
	if got := turn("previous", true); got != "sess-1" {
		t.Fatalf("fresh session = %q", got)
	}
	if got := turn("previous", false); got != "previous" {
		t.Fatalf("previous session redirected to %q", got)
	}
	if got := turn("sess-1", false); got != "sess-1" {
		t.Fatalf("new session resumed as %q", got)
	}
	if n := len(m.ListInstances()); n != 2 {
		t.Fatalf("got %d pooled instances, want 2", n)
	}
}

func TestInstanceLimitReservesCapacityDuringStartup(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	cfg.MaxInstances = 1
	entered, release := make(chan struct{}), make(chan struct{})
	setupErr := errors.New("setup failed")
	var starts atomic.Int32
	cfg.factory = func(req acpclient.OpenRequest) (acpclient.Agent, error) {
		if starts.Add(1) == 1 {
			close(entered)
			<-release
			return nil, setupErr
		}
		return fakePoolFactory(req)
	}
	resolve := func(thread string) error {
		_, err := m.resolveInstance(t.Context(), buildScope(cfg.OwnerID, cfg.CWD, thread, "", ""), cfg, TurnRequest{ThreadID: thread, Input: "test"})
		return err
	}
	first := make(chan error, 1)
	go func() { first <- resolve("first") }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("first startup did not begin")
	}
	err := resolve("second")
	close(release)
	if got := <-first; !errors.Is(got, setupErr) {
		t.Fatalf("first start: %v", got)
	}
	if !errors.Is(err, ErrCapacityExceeded) || starts.Load() != 1 {
		t.Fatalf("concurrent start: err=%v attempts=%d", err, starts.Load())
	}
	if err := resolve("second"); err != nil {
		t.Fatalf("failed start held the slot: %v", err)
	}
}

func TestFullPoolCanRestartAndReloadOnOneThread(t *testing.T) {
	for _, supplied := range []string{"previous", ""} {
		t.Run("fresh-from-"+supplied, func(t *testing.T) {
			m := newTestManager()
			defer m.Close()
			cfg := testRuntimeConfig(t)
			cfg.MaxInstances = 1
			cfg.Normalize()
			turn := func(id string, fresh bool, want string) {
				t.Helper()
				var got string
				req := TurnRequest{ThreadID: "thread", SessionID: id, FreshSession: fresh, Input: "hi"}
				err := m.serveTurn(t.Context(), cfg, req, func(ev TurnEvent) error {
					if ev.Event == "session" {
						got = ev.SessionID
					}
					return nil
				}, false)
				if err != nil || got != want || len(m.ListInstances()) != 1 {
					t.Fatalf("turn(%q, fresh=%t) = %q, %v, want %q and one process", id, fresh, got, err, want)
				}
			}
			turn("previous", false, "previous")
			turn(supplied, true, "sess-1")
			turn("previous", false, "previous")
			turn("sess-1", false, "sess-1")
		})
	}
}

func TestFreshTurnAtCapacityPreservesNonReloadableThread(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	cfg.MaxInstances = 1
	cfg.Normalize()
	req := TurnRequest{ThreadID: "thread", Input: "hello", ClientScope: "client"}
	if err := m.serveTurn(t.Context(), cfg, req, nil, false); err != nil {
		t.Fatal(err)
	}
	scope := m.ListInstances()[0].Scope
	original := m.instances[scope].instance
	original.capabilities.Load = false
	req.FreshSession = true
	if err := m.serveTurn(t.Context(), cfg, req, nil, false); !errors.Is(err, ErrCapacityExceeded) {
		t.Fatalf("fresh turn displaced a non-reloadable session: %v", err)
	}
	req.FreshSession = false
	if err := m.serveTurn(t.Context(), cfg, req, nil, false); err != nil {
		t.Fatal(err)
	}
	if !original.alive() || m.instances[scope].instance != original {
		t.Fatal("ordinary turn lost the original session")
	}
}

func TestFullPoolPreservesIneligibleSessions(t *testing.T) {
	for _, reason := range []string{"active", "other client", "other thread", "other workspace", "other model", "no load", "ordinary turn"} {
		t.Run(reason, func(t *testing.T) {
			m := newTestManager()
			defer m.Close()
			cfg := testRuntimeConfig(t)
			cfg.MaxInstances = 1
			scope := buildScope(cfg.OwnerID, cfg.CWD, "thread", "previous", "")
			inst, err := m.resolveInstance(t.Context(), scope, cfg, TurnRequest{ThreadID: "thread", SessionID: "previous"})
			if err != nil {
				t.Fatal(err)
			}
			req := TurnRequest{ThreadID: "thread", CWD: cfg.CWD, FreshSession: true}
			switch reason {
			case "active":
				release, err := m.active.Begin(scope)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "other client":
				req.ClientScope = "different"
			case "other thread":
				req.ThreadID = "different"
			case "other workspace":
				req.CWD = t.TempDir()
			case "other model":
				req.Model = "another"
			case "no load":
				inst.capabilities.Load = false
			case "ordinary turn":
				req.FreshSession = false
			}
			target := buildScope(cfg.OwnerID, req.CWD, req.ThreadID, "", req.Model)
			_, err = m.resolveInstance(t.Context(), target, cfg, req)
			if !errors.Is(err, ErrCapacityExceeded) || !inst.alive() {
				t.Fatalf("old session disturbed: err=%v alive=%t", err, inst.alive())
			}
		})
	}
}

func TestInvalidScopeCannotCreateUntrackedInstance(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	cfg.MaxInstances = 1
	cfg.Normalize()
	for _, req := range []TurnRequest{
		{ThreadID: "t", Model: "bad\x00model"},
		{ThreadID: "t", SessionID: "bad\x00session"},
		{ThreadID: "bad\x00thread"},
	} {
		req.Input = "hello"
		err := m.serveTurn(t.Context(), cfg, req, nil, false)
		if !errors.Is(err, ErrInvalidRequest) || len(m.ListInstances()) != 0 {
			t.Fatalf("invalid scope was admitted: err=%v instances=%v", err, m.ListInstances())
		}
	}
}

func TestInvalidTurnCWDIsAClientError(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	for _, cwd := range []string{"relative", t.TempDir()} {
		req := TurnRequest{ThreadID: "thread", Input: "hi", CWD: cwd}
		err := m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, req, nil)
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("cwd %q: got %v, want invalid request", cwd, err)
		}
	}
}

func TestIdleTTLStartsAtTurnEndAndIsCheckedBeforeReuse(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	cfg.Normalize()
	cfg.IdleTTL = time.Minute
	var done time.Time
	req := TurnRequest{ThreadID: "t", Input: "hi"}
	err := m.serveTurn(t.Context(), cfg, req, func(ev TurnEvent) error {
		if ev.Event == "done" {
			done = time.Now()
		}
		return nil
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	entries := m.ListInstances()
	if len(entries) != 1 || done.IsZero() || entries[0].LastUsed.Before(done) {
		t.Fatalf("last use did not include turn duration: %+v, done=%v", entries, done)
	}
	scope := entries[0].Scope
	item := m.instances[scope]
	item.lastUsed = time.Now().Add(-2 * cfg.IdleTTL)
	next, err := m.resolveInstance(t.Context(), scope, cfg, req)
	if err != nil || item.instance == next || item.instance.alive() {
		t.Fatalf("expired instance reused: err=%v", err)
	}
}

func TestCapacityReclaimsIdleSlotsBeforeJanitor(t *testing.T) {
	for _, reason := range []string{"dead", "expired", "retired"} {
		t.Run(reason, func(t *testing.T) {
			m := newTestManager()
			defer m.Close()
			cfg := testRuntimeConfig(t)
			cfg.MaxInstances = 1
			cfg.IdleTTL = time.Minute
			scope := buildScope(cfg.OwnerID, cfg.CWD, "old", "", "")
			old, err := m.resolveInstance(t.Context(), scope, cfg, TurnRequest{ThreadID: "old"})
			if err != nil {
				t.Fatal(err)
			}
			switch reason {
			case "dead":
				transportOf(t, old).kill()
			case "expired":
				m.instances[scope].lastUsed = time.Now().Add(-time.Hour)
			case "retired":
				m.instances[scope].retired = true
			}
			next := buildScope(cfg.OwnerID, cfg.CWD, "next", "", "")
			resolve := func() error {
				_, err := m.resolveInstance(t.Context(), next, cfg, TurnRequest{ThreadID: "next"})
				return err
			}
			release, err := m.active.Begin(scope)
			if err != nil {
				t.Fatal(err)
			}
			if err := resolve(); !errors.Is(err, ErrCapacityExceeded) {
				t.Fatalf("active slot evicted: %v", err)
			}
			release()
			if err := resolve(); err != nil {
				t.Fatalf("idle slot still occupied: %v", err)
			}
			if !old.closed.Load() || len(m.ListInstances()) != 1 {
				t.Fatal("old slot was not closed and replaced")
			}
		})
	}
}

func TestExplicitSessionMovesOnlyWithinTrustedClientScope(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	cfg.MaxInstances = 1
	resolve := func(req TurnRequest) (*instance, error) {
		scope := buildScope(cfg.OwnerID, req.CWD, req.ThreadID, req.SessionID, req.Model)
		return m.resolveInstance(t.Context(), scope, cfg, req)
	}
	req := TurnRequest{ThreadID: "first", ClientScope: "trusted", CWD: cfg.CWD, Input: "hi"}
	inst, err := resolve(req)
	if err != nil {
		t.Fatal(err)
	}
	req.ThreadID = "second"
	req.SessionID = inst.sessionID
	for _, change := range []func(*TurnRequest){
		func(r *TurnRequest) { r.ClientScope = "other" },
		func(r *TurnRequest) { r.ClientScope = "" },
		func(r *TurnRequest) { r.SessionID = "other" },
	} {
		other := req
		change(&other)
		if got, err := resolve(other); got != nil || !errors.Is(err, ErrCapacityExceeded) {
			t.Fatalf("unrelated thread obtained a process: %p %v", got, err)
		}
	}
	release, err := m.active.Begin(buildScope(cfg.OwnerID, cfg.CWD, "first", "", cfg.DefaultModel))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := resolve(req); got != nil || !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("active session moved: %p %v", got, err)
	}
	release()
	for _, name := range []string{"second", "third"} {
		req.ThreadID = name
		if got, err := resolve(req); err != nil || got != inst {
			t.Fatalf("move to %q: %p %v", name, got, err)
		}
	}
	if m.CloseThread(cfg.OwnerID, "first") != 0 || m.CloseThread(cfg.OwnerID, "third") != 1 {
		t.Fatal("operator thread binding was not updated")
	}
}

func TestExpiredWriterIsClosedBeforeExplicitLoad(t *testing.T) {
	for _, action := range []string{"continue", "transcript"} {
		t.Run(action, func(t *testing.T) {
			m := newTestManager()
			defer m.Close()
			cfg := testRuntimeConfig(t)
			cfg.IdleTTL = time.Minute
			var writer *instance
			cfg.factory = func(req acpclient.OpenRequest) (acpclient.Agent, error) {
				if writer != nil && writer.alive() {
					return nil, errors.New("previous writer still owns the session")
				}
				return fakePoolFactory(req)
			}
			cfg.Normalize()
			publishTestOwner(t, m, cfg)
			req := TurnRequest{ThreadID: "t", Input: "hello", ClientScope: "client"}
			if err := m.serveTurn(t.Context(), cfg, req, nil, false); err != nil {
				t.Fatal(err)
			}
			item := m.instances[m.ListInstances()[0].Scope]
			writer = item.instance
			item.lastUsed = time.Now().Add(-time.Hour)
			req.SessionID = writer.sessionID
			var err error
			if action == "continue" {
				err = m.serveTurn(t.Context(), cfg, req, nil, false)
			} else {
				_, err = m.LoadConfiguredTranscript(t.Context(), cfg.OwnerID, cfg, TranscriptRequest{SessionID: req.SessionID})
			}
			if err != nil || writer.alive() {
				t.Fatalf("load after expiry: %v, old writer alive=%v", err, writer.alive())
			}
		})
	}
}

func TestConcurrentRestoreOnDifferentThreadsStartsOneProcess(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	cfg.Normalize()
	started, resume := make(chan struct{}), make(chan struct{})
	var opens atomic.Int32
	cfg.factory = func(req acpclient.OpenRequest) (acpclient.Agent, error) {
		if opens.Add(1) == 1 {
			close(started)
			<-resume
		}
		return fakePoolFactory(req)
	}
	restore := func(thread string) error {
		req := TurnRequest{ThreadID: thread, ClientScope: "client", SessionID: "saved", Input: "hi"}
		return m.serveTurn(t.Context(), cfg, req, nil, false)
	}
	first := make(chan error, 1)
	go func() { first <- restore("a") }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(resume)
		t.Fatal("restore did not start")
	}
	err := restore("b")
	close(resume)
	if got := <-first; got != nil {
		t.Fatal(got)
	}
	if !errors.Is(err, ErrSessionBusy) || opens.Load() != 1 {
		t.Fatalf("duplicate restore: err=%v, starts=%d", err, opens.Load())
	}
	if err := restore("b"); err != nil || opens.Load() != 1 {
		t.Fatalf("later continuation: err=%v, starts=%d", err, opens.Load())
	}
}

func TestImplicitWriterBlocksExplicitLoadAcrossWorkspaceAndModel(t *testing.T) {
	m := newTestManager()
	defer m.Close()
	cfg := testRuntimeConfig(t)
	cfg.MaxInstances = 2
	otherCWD := t.TempDir()
	cfg.AllowedRoots = []string{cfg.CWD, otherCWD}
	cfg.Normalize()
	req := TurnRequest{ThreadID: "first", Input: "hello", ClientScope: "trusted"}
	var variants []TurnRequest
	err := m.serveTurn(t.Context(), cfg, req, func(ev TurnEvent) error {
		if ev.Event != "session" {
			return nil
		}
		variants = []TurnRequest{
			{ThreadID: "second", Input: "hi", ClientScope: req.ClientScope, SessionID: ev.SessionID, CWD: otherCWD},
			{ThreadID: "second", Input: "hi", ClientScope: req.ClientScope, SessionID: ev.SessionID, Model: "other"},
		}
		for _, other := range variants {
			if err := m.serveTurn(t.Context(), cfg, other, nil, false); !errors.Is(err, ErrSessionBusy) {
				t.Fatalf("concurrent continuation: %v", err)
			}
		}
		return nil
	}, false)
	if err != nil || len(variants) != 2 {
		t.Fatalf("implicit turn: %v", err)
	}
	for _, other := range variants {
		if err := m.serveTurn(t.Context(), cfg, other, nil, false); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("incompatible continuation: %v", err)
		}
	}
	if got := len(m.ListInstances()); got != 1 {
		t.Fatalf("instances = %d", got)
	}
	req.SessionID = variants[0].SessionID
	req.ThreadID = "second"
	if err := m.serveTurn(t.Context(), cfg, req, nil, false); err != nil {
		t.Fatal(err)
	}
}
