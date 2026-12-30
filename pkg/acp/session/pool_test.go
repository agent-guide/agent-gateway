package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/acp"
	acpclient "github.com/agent-guide/agent-gateway/pkg/acp/client"
	acptransport "github.com/agent-guide/agent-gateway/pkg/acp/transport"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func cappedManager(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManagerWithPool(acp.PoolConfig{MaxTotalInstances: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestGlobalLimitReservesAcrossOwnersAndReaders(t *testing.T) {
	for _, kind := range []string{"reader", "turn"} {
		t.Run(kind, func(t *testing.T) {
			m := cappedManager(t)
			cfg := testRuntimeConfig(t)
			entered, release := make(chan struct{}), make(chan struct{})
			failed := errors.New("open failed")
			cfg.factory = func(acpclient.OpenRequest) (acpclient.Agent, error) {
				close(entered)
				<-release
				return nil, failed
			}
			publishTestOwner(t, m, cfg)
			result := make(chan error, 1)
			go func() {
				if kind == "reader" {
					_, err := m.ListConfiguredSessions(t.Context(), cfg.OwnerID, cfg, ListSessionsRequest{})
					result <- err
					return
				}
				_, err := m.resolveInstance(t.Context(), buildScope(cfg.OwnerID, cfg.CWD, "a", "", ""), cfg, TurnRequest{ThreadID: "a"})
				result <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("first open did not start")
			}
			other := testRuntimeConfig(t)
			other.OwnerID = "other"
			other.MaxInstances = 40
			publishTestOwner(t, m, other)
			scope := buildScope(other.OwnerID, other.CWD, "b", "", "")
			turn := func() error {
				_, err := m.resolveInstance(t.Context(), scope, other, TurnRequest{ThreadID: "b"})
				return err
			}
			turnErr := turn()
			_, listErr := m.ListConfiguredSessions(t.Context(), other.OwnerID, other, ListSessionsRequest{})
			_, transcriptErr := m.LoadConfiguredTranscript(t.Context(), other.OwnerID, other, TranscriptRequest{SessionID: "s"})
			stats := m.PoolStats()
			close(release)
			if err := <-result; !errors.Is(err, failed) {
				t.Fatal(err)
			}
			for _, err := range []error{turnErr, listErr, transcriptErr} {
				if !errors.Is(err, ErrCapacityExceeded) {
					t.Fatalf("concurrent request: %v", err)
				}
			}
			if stats.Total() != 1 || stats.Rejections != 3 ||
				(kind == "reader" && stats.Readers != 1) || (kind == "turn" && stats.Starting != 1) {
				t.Fatalf("stats=%+v", stats)
			}
			if err := turn(); err != nil {
				t.Fatalf("leaked reservation: %v", err)
			}
		})
	}
}

func TestGlobalLimitReclaimsOnlyEligibleIdleProcesses(t *testing.T) {
	m := cappedManager(t)
	a, b := testRuntimeConfig(t), testRuntimeConfig(t)
	a.IdleTTL = time.Minute
	b.OwnerID = "b"
	open := func(cfg Config, fresh bool) (*instance, error) {
		return m.resolveInstance(t.Context(), buildScope(cfg.OwnerID, cfg.CWD, "thread", "", ""), cfg, TurnRequest{ThreadID: "thread", FreshSession: fresh})
	}
	first, err := open(a, false)
	if err != nil {
		t.Fatal(err)
	}
	if reused, err := open(a, false); err != nil || reused != first {
		t.Fatalf("reuse: %v", err)
	}
	if _, err := open(b, true); !errors.Is(err, ErrCapacityExceeded) || !first.alive() {
		t.Fatalf("unrelated live writer displaced: %v", err)
	}
	first.capabilities.Load = false
	if _, err := open(a, true); !errors.Is(err, ErrCapacityExceeded) || !first.alive() {
		t.Fatalf("lost non-restorable writer: %v", err)
	}
	first.capabilities.Load = true
	second, err := open(a, true)
	if err != nil || first.alive() || second == first {
		t.Fatalf("same-thread replacement: %v", err)
	}
	scope := m.ListInstances()[0].Scope
	release, err := m.active.Begin(scope)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.instances[scope].lastUsed = time.Now().Add(-2 * time.Minute)
	m.mu.Unlock()
	if _, err := open(b, false); !errors.Is(err, ErrCapacityExceeded) || !second.alive() || m.PoolStats().Active != 1 {
		t.Fatalf("displaced active writer: %v", err)
	}
	release()
	if _, err := open(b, false); err != nil || second.alive() {
		t.Fatalf("expired writer was not reclaimed: %v", err)
	}
	_, cleanup := m.RetireOwnerDeferred(b.OwnerID, "")
	if _, err := open(a, false); !errors.Is(err, ErrCapacityExceeded) || m.PoolStats().Closing != 1 {
		t.Fatalf("prematurely reused detached slot: %v", err)
	}
	cleanup()
	if _, err := open(a, false); err != nil {
		t.Fatalf("cleanup leaked a slot: %v", err)
	}
}

type exitedAgent struct{ stubAgent }
type exitedTransport struct{ *fakePoolTransport }

func (exitedAgent) Open(context.Context, acptransport.Handlers) (acptransport.Transport, error) {
	return exitedTransport{newFakePoolTransport()}, nil
}
func (exitedTransport) Request(context.Context, string, any) (json.RawMessage, error) {
	return nil, errors.Join(errors.New("private stderr"), &acptransport.ProcessExitError{ExitCode: -1, Signal: "aborted"})
}

func TestInitializeFailureReleasesGlobalCapacityAndLogsSafeStatus(t *testing.T) {
	for _, kind := range []string{"writer", "transcript"} {
		t.Run(kind, func(t *testing.T) {
			m := cappedManager(t)
			core, logs := observer.New(zap.WarnLevel)
			ctx := WithDiagnosticLogger(t.Context(), zap.New(core))
			cfg := testRuntimeConfig(t)
			cfg.factory = func(acpclient.OpenRequest) (acpclient.Agent, error) { return exitedAgent{}, nil }
			publishTestOwner(t, m, cfg)
			var err error
			if kind == "writer" {
				_, err = m.resolveInstance(ctx, "scope", cfg, TurnRequest{})
			} else {
				_, err = m.LoadConfiguredTranscript(ctx, cfg.OwnerID, cfg, TranscriptRequest{SessionID: "s"})
			}
			if err == nil {
				t.Fatal("expected failure")
			}
			if s := m.PoolStats(); s.Total() != 0 || s.InitializeFailures != 1 {
				t.Fatal(s)
			}
			entries := logs.FilterMessage("acp: initialize failed").All()
			if len(entries) != 1 {
				t.Fatal(entries)
			}
			fields := entries[0].ContextMap()
			if fields["cause"] != "process_exit" || fields["signal"] != "aborted" || fields["instances"] != int64(1) || fields["max_total_instances"] != int64(1) {
				t.Fatal(fields)
			}
			raw, err := json.Marshal(fields)
			if err != nil || strings.Contains(string(raw), "private") {
				t.Fatalf("unsafe diagnostic %s: %v", raw, err)
			}
		})
	}
}

func TestOwnerLimitCountsDeferredCleanup(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	cfg := testRuntimeConfig(t)
	cfg.MaxInstances = 1
	open := func(cfg Config) error {
		scope := buildScope(cfg.OwnerID, cfg.CWD, "thread", "", "")
		_, err := m.resolveInstance(t.Context(), scope, cfg, TurnRequest{ThreadID: "thread"})
		return err
	}
	if err := open(cfg); err != nil {
		t.Fatal(err)
	}
	_, cleanup := m.RetireOwnerDeferred(cfg.OwnerID, "")
	defer cleanup()
	if err := open(cfg); !errors.Is(err, ErrCapacityExceeded) {
		t.Fatalf("reused owner's slot before cleanup: %v", err)
	}
	other := cfg
	other.OwnerID = "other"
	if err := open(other); err != nil {
		t.Fatalf("unrelated owner rejected: %v", err)
	}
	cleanup()
	if err := open(cfg); err != nil {
		t.Fatalf("owner's slot not released: %v", err)
	}
	if stats := m.PoolStats(); stats.Closing != 0 || stats.Total() != 2 || stats.Rejections != 1 {
		t.Fatal(stats)
	}
}

func TestReadersRejectRetiredConfigBeforeOpeningProcess(t *testing.T) {
	m := cappedManager(t)
	cfg := testRuntimeConfig(t)
	publishTestOwner(t, m, cfg)
	cfg.factory = func(acpclient.OpenRequest) (acpclient.Agent, error) {
		t.Fatal("retired reader opened a process")
		return nil, nil
	}
	for _, keep := range []string{"new-fingerprint", ""} {
		m.RetireOwner(cfg.OwnerID, keep)
		_, listErr := m.ListConfiguredSessions(t.Context(), cfg.OwnerID, cfg, ListSessionsRequest{})
		_, loadErr := m.LoadConfiguredTranscript(t.Context(), cfg.OwnerID, cfg, TranscriptRequest{SessionID: "s"})
		if !errors.Is(listErr, ErrRuntimeConfigRetired) || !errors.Is(loadErr, ErrRuntimeConfigRetired) {
			t.Fatalf("list %v, transcript %v", listErr, loadErr)
		}
		if s := m.PoolStats(); s.Total() != 0 || s.Rejections != 0 {
			t.Fatal(s)
		}
	}
}

func publishTestOwner(t *testing.T, m *Manager, cfg Config) {
	t.Helper()
	fp, err := cfg.Fingerprint(cfg.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	m.RetireOwner(cfg.OwnerID, fp)
}

func TestReplacementRetiredDuringCleanupDoesNotStart(t *testing.T) {
	for _, operation := range []string{"turn", "transcript"} {
		t.Run(operation, func(t *testing.T) {
			m := cappedManager(t)
			cfg := testRuntimeConfig(t)
			cfg.Normalize()
			publishTestOwner(t, m, cfg)
			scope := buildScope(cfg.OwnerID, cfg.CWD, "old", "", "")
			inst, err := m.resolveInstance(t.Context(), scope, cfg, TurnRequest{ThreadID: "old"})
			if err != nil {
				t.Fatal(err)
			}
			transportOf(t, inst).kill()
			unsubscribe := inst.metaUnsub
			inst.metaUnsub = func() error {
				if s := m.PoolStats(); s.Total() != 1 || s.Closing != 0 {
					t.Errorf("slot not reserved during cleanup: %+v", s)
				}
				m.RetireOwner(cfg.OwnerID, "")
				return unsubscribe()
			}
			cfg.factory = func(acpclient.OpenRequest) (acpclient.Agent, error) {
				t.Fatal("retirement during cleanup did not stop the open")
				return nil, nil
			}
			if operation == "turn" {
				err = m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, TurnRequest{ThreadID: "next", Input: "hi"}, nil)
			} else {
				_, err = m.LoadConfiguredTranscript(t.Context(), cfg.OwnerID, cfg, TranscriptRequest{SessionID: inst.sessionID})
			}
			if !errors.Is(err, ErrRuntimeConfigRetired) || m.PoolStats().Total() != 0 {
				t.Fatalf("err=%v stats=%+v", err, m.PoolStats())
			}
		})
	}
}

func TestOwnerLimitDoesNotSweepUnrelatedAgents(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	a, b := testRuntimeConfig(t), testRuntimeConfig(t)
	a.MaxInstances = 1
	b.OwnerID, b.IdleTTL = "b", time.Minute
	open := func(cfg Config, thread string) error {
		scope := buildScope(cfg.OwnerID, cfg.CWD, thread, "", "")
		_, err := m.resolveInstance(t.Context(), scope, cfg, TurnRequest{ThreadID: thread})
		return err
	}
	if err := open(b, "idle"); err != nil {
		t.Fatal(err)
	}
	if err := open(a, "first"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.instances[buildScope(b.OwnerID, b.CWD, "idle", "", "")].lastUsed = time.Now().Add(-time.Hour)
	m.mu.Unlock()
	if err := open(a, "second"); !errors.Is(err, ErrCapacityExceeded) {
		t.Fatal(err)
	}
	if len(m.ListOwnerInstances(b.OwnerID)) != 1 {
		t.Fatal("per-Agent rejection waited for an unrelated Agent's cleanup")
	}
}

func TestNilManagerPoolStats(t *testing.T) {
	var m *Manager
	if s := m.PoolStats(); s != (PoolStats{}) {
		t.Fatalf("nil manager stats = %+v", s)
	}
	if _, ok := m.ConfiguredSessionCapabilities("owner", "fp"); ok {
		t.Fatal("nil manager reported session capabilities")
	}
	cfg := testRuntimeConfig(t)
	if _, err := m.ListConfiguredSessions(t.Context(), cfg.OwnerID, cfg, ListSessionsRequest{}); err == nil {
		t.Fatal("nil manager accepted ListConfiguredSessions")
	}
	if _, err := m.LoadConfiguredTranscript(t.Context(), cfg.OwnerID, cfg, TranscriptRequest{SessionID: "s"}); err == nil {
		t.Fatal("nil manager accepted LoadConfiguredTranscript")
	}
}

type panicInitializeAgent struct {
	stubAgent
	transport *fakePoolTransport
}

func (a panicInitializeAgent) Open(context.Context, acptransport.Handlers) (acptransport.Transport, error) {
	return a.transport, nil
}

func (panicInitializeAgent) InitializeParams() map[string]any { panic("initialize") }

func TestPoolSlotsReleasedOnPanic(t *testing.T) {
	for _, kind := range []string{"writer", "transcript_reader", "writer_after_open", "transcript_reader_after_open"} {
		t.Run(kind, func(t *testing.T) {
			m := cappedManager(t)
			cfg := testRuntimeConfig(t)
			publishTestOwner(t, m, cfg)
			var opened *fakePoolTransport
			cfg.factory = func(acpclient.OpenRequest) (acpclient.Agent, error) {
				if strings.HasSuffix(kind, "_after_open") {
					opened = newFakePoolTransport()
					return panicInitializeAgent{transport: opened}, nil
				}
				panic("boom")
			}
			recovered := false
			func() {
				defer func() {
					if recover() != nil {
						recovered = true
					}
				}()
				if strings.HasPrefix(kind, "writer") {
					_, _ = m.resolveInstance(t.Context(), buildScope(cfg.OwnerID, cfg.CWD, "t", "", ""), cfg, TurnRequest{ThreadID: "t"})
				} else {
					_, _ = m.LoadConfiguredTranscript(t.Context(), cfg.OwnerID, cfg, TranscriptRequest{SessionID: "s"})
				}
			}()
			if !recovered {
				t.Fatal("expected panic")
			}
			if s := m.PoolStats(); s.Total() != 0 {
				t.Fatalf("leaked slot after panic: %+v", s)
			}
			m.mu.Lock()
			pending := len(m.pendingWriters)
			m.mu.Unlock()
			if pending != 0 {
				t.Fatalf("leaked pendingWriters after panic: %d", pending)
			}
			if opened != nil && opened.Alive() {
				t.Fatal("released slot while the adapter was still running")
			}
		})
	}
}

func TestReaderCleanupDoesNotUncoverEmptyOwnerWriter(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	inst := &instance{cfg: Config{OwnerID: ""}, t: newFakePoolTransport()}
	m.mu.Lock()
	cleanup := m.trackCleanupLocked([]*instance{inst}, cleanupCoverage{global: true})
	pending := m.pendingWriters[""]
	closing := m.closing
	m.mu.Unlock()
	if pending != 1 || closing != 0 {
		t.Fatalf("pending=%d closing=%d, want pending=1 closing=0", pending, closing)
	}
	cleanup()
	m.mu.Lock()
	remaining := len(m.pendingWriters)
	m.mu.Unlock()
	if remaining != 0 || m.PoolStats().Total() != 0 {
		t.Fatalf("leaked cleanup state: remaining=%d stats=%+v", remaining, m.PoolStats())
	}
}

func TestManagerCloseDuringCleanupStopsUnenforcedReplacement(t *testing.T) {
	m := cappedManager(t)
	cfg := testRuntimeConfig(t)
	scope := buildScope(cfg.OwnerID, cfg.CWD, "old", "", "")
	inst, err := m.resolveInstance(t.Context(), scope, cfg, TurnRequest{ThreadID: "old"})
	if err != nil {
		t.Fatal(err)
	}
	transportOf(t, inst).kill()
	unsubscribe := inst.metaUnsub
	inst.metaUnsub = func() error {
		m.Close()
		return unsubscribe()
	}
	cfg.factory = func(acpclient.OpenRequest) (acpclient.Agent, error) {
		t.Fatal("manager close during cleanup did not stop replacement start")
		return nil, nil
	}
	_, err = m.resolveInstance(t.Context(), buildScope(cfg.OwnerID, cfg.CWD, "next", "", ""), cfg, TurnRequest{ThreadID: "next"})
	if !errors.Is(err, ErrRuntimeConfigRetired) || m.PoolStats().Total() != 0 {
		t.Fatalf("err=%v stats=%+v", err, m.PoolStats())
	}
}

func TestSessionLoadWhileJanitorClosesWriter(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	cfg := testRuntimeConfig(t)
	cfg.IdleTTL = time.Minute
	cfg.Normalize()
	publishTestOwner(t, m, cfg)
	scope := buildScope(cfg.OwnerID, cfg.CWD, "old", "", "")
	writer, err := m.resolveInstance(t.Context(), scope, cfg, TurnRequest{ThreadID: "old", ClientScope: "client"})
	if err != nil {
		t.Fatal(err)
	}
	// Hold cleanup after the writer leaves the pool but before its process exits.
	closing, resume := make(chan struct{}), make(chan struct{})
	unsubscribe := writer.metaUnsub
	writer.metaUnsub = func() error {
		close(closing)
		<-resume
		return unsubscribe()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.reapIdle(time.Now().Add(time.Hour))
	}()
	<-closing
	load := func(id string) error {
		_, err := m.LoadConfiguredTranscript(t.Context(), cfg.OwnerID, cfg, TranscriptRequest{SessionID: id})
		return err
	}
	otherErr := load("other")
	readErr := load(writer.sessionID)
	req := TurnRequest{ThreadID: "new", ClientScope: "client", SessionID: writer.sessionID, Input: "hi"}
	turnErr := m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, req, nil)
	close(resume)
	<-done
	if otherErr != nil || !errors.Is(readErr, ErrSessionBusy) || !errors.Is(turnErr, ErrSessionBusy) {
		t.Fatalf("during cleanup: unrelated=%v transcript=%v continuation=%v", otherErr, readErr, turnErr)
	}
	if err := load(writer.sessionID); err != nil {
		t.Fatalf("transcript after cleanup: %v", err)
	}
	if err := m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, req, nil); err != nil {
		t.Fatalf("continuation after cleanup: %v", err)
	}
}

func TestActiveClosingWriterKeepsSessionBusy(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.Close)
	cfg := testRuntimeConfig(t)
	cfg.Normalize()
	publishTestOwner(t, m, cfg)
	scope := buildScope(cfg.OwnerID, cfg.CWD, "old", "", "")
	writer, err := m.resolveInstance(t.Context(), scope, cfg, TurnRequest{ThreadID: "old", ClientScope: "client"})
	if err != nil {
		t.Fatal(err)
	}
	release, err := m.active.Begin(scope)
	if err != nil {
		t.Fatal(err)
	}
	// Hold active teardown (such as overflow or interrupted replay) after closed=true.
	closing, resume := make(chan struct{}), make(chan struct{})
	unsubscribe := writer.metaUnsub
	writer.metaUnsub = func() error {
		close(closing)
		<-resume
		return unsubscribe()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.close()
	}()
	<-closing
	load := func(id string) error {
		_, err := m.LoadConfiguredTranscript(t.Context(), cfg.OwnerID, cfg, TranscriptRequest{SessionID: id})
		return err
	}
	otherErr := load("other")
	readErr := load(writer.sessionID)
	req := TurnRequest{ThreadID: "new", ClientScope: "client", SessionID: writer.sessionID, Input: "hi"}
	turnErr := m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, req, nil)
	close(resume)
	<-done
	release()
	if otherErr != nil || !errors.Is(readErr, ErrSessionBusy) || !errors.Is(turnErr, ErrSessionBusy) {
		t.Fatalf("during active close: unrelated=%v transcript=%v continuation=%v", otherErr, readErr, turnErr)
	}
	if err := load(writer.sessionID); err != nil {
		t.Fatalf("transcript after active close: %v", err)
	}
	if err := m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, req, nil); err != nil {
		t.Fatalf("continuation after active close: %v", err)
	}
}

func TestExpiredWriterWithDifferentWorkspaceOrModelIsReapedOnContinuation(t *testing.T) {
	for _, variant := range []string{"cwd", "model"} {
		t.Run(variant, func(t *testing.T) {
			m := NewManager()
			t.Cleanup(m.Close)
			cfg := testRuntimeConfig(t)
			cfg.IdleTTL = time.Minute
			otherCWD := t.TempDir()
			cfg.AllowedRoots = []string{cfg.CWD, otherCWD}
			var writer *instance
			cfg.factory = func(req acpclient.OpenRequest) (acpclient.Agent, error) {
				if writer != nil && writer.alive() {
					return nil, errors.New("expired writer still owns the session")
				}
				return fakePoolFactory(req)
			}
			cfg.Normalize()
			publishTestOwner(t, m, cfg)
			initial := TurnRequest{ThreadID: "first", ClientScope: "trusted", Input: "hello"}
			if err := m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, initial, nil); err != nil {
				t.Fatal(err)
			}
			scope := m.ListInstances()[0].Scope
			m.mu.Lock()
			item := m.instances[scope]
			writer = item.instance
			item.lastUsed = time.Now().Add(-time.Hour)
			m.mu.Unlock()
			next := TurnRequest{ThreadID: "second", ClientScope: "trusted", SessionID: writer.sessionID, Input: "hi"}
			if variant == "cwd" {
				next.CWD = otherCWD
			} else {
				next.Model = "other"
			}
			if err := m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, next, nil); err != nil || writer.alive() {
				t.Fatalf("continuation after expiry (%s): err=%v, old writer alive=%v", variant, err, writer.alive())
			}
		})
	}
}

func TestContinuationReplacesClosedWriterOnSameScope(t *testing.T) {
	m := cappedManager(t)
	cfg := testRuntimeConfig(t)
	cfg.Normalize()
	publishTestOwner(t, m, cfg)
	req := TurnRequest{ThreadID: "thread", ClientScope: "client", SessionID: "saved", Input: "resume"}
	scope := buildScope(cfg.OwnerID, canonicalCWD(cfg.CWD), req.ThreadID, req.SessionID, "")
	writer, err := m.resolveInstance(t.Context(), scope, cfg, req)
	if err != nil {
		t.Fatal(err)
	}
	// A failed replay or prompt overflow closes the transport in place.
	writer.close()
	if err := m.ServeConfiguredTurn(t.Context(), cfg.OwnerID, cfg, req, nil); err != nil {
		t.Fatalf("retry before the next janitor sweep: %v", err)
	}
	if got := m.ListInstances(); len(got) != 1 || !got[0].Alive || got[0].SessionID != req.SessionID {
		t.Fatalf("restored writer: %+v", got)
	}
}

func TestCleanupReleasesEachExitedWriterIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestManager()
		m.pool.MaxTotalInstances = 2
		resume := make(chan struct{})
		defer close(resume)
		slow := &instance{cfg: Config{OwnerID: "slow"}, sessionID: "s", t: newFakePoolTransport()}
		slow.metaUnsub = func() error { <-resume; return nil }
		fast := &instance{cfg: Config{OwnerID: "fast"}, sessionID: "f", t: newFakePoolTransport()}
		m.mu.Lock()
		cleanup := m.trackCleanupLocked([]*instance{slow, fast}, cleanupCoverage{})
		m.mu.Unlock()
		go cleanup()
		synctest.Wait()

		if s := m.PoolStats(); s.Closing != 1 || s.Total() != 1 {
			t.Errorf("finished process still counts toward capacity: %+v", s)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.sessionClosingLocked("fast", "f", "") || m.atCapacityLocked(Config{OwnerID: "fast", MaxInstances: 1}) {
			t.Error("finished writer still prevents restoring its session")
		}
		if !m.sessionClosingLocked("slow", "s", "") || !m.ownerFullLocked(Config{OwnerID: "slow", MaxInstances: 1}) {
			t.Error("slow writer released before exit")
		}
	})
}

func TestCoveredCleanupReleasesExtraSlotsRegardlessOfVictimOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fastFirst bool
		sameOwner bool
	}{
		{"global_fast_first", true, false},
		{"global_slow_first", false, false},
		{"owner_fast_first", true, true},
		{"owner_slow_first", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newTestManager()
				m.pool.MaxTotalInstances = 2
				resume := make(chan struct{})
				slowOwner, fastOwner := "slow", "fast"
				cover := cleanupCoverage{global: true, ownerID: "caller"}
				if tc.sameOwner {
					slowOwner, fastOwner = "caller", "caller"
				}
				slow := &instance{cfg: Config{OwnerID: slowOwner}, sessionID: "s", t: newFakePoolTransport()}
				slow.metaUnsub = func() error { <-resume; return nil }
				fast := &instance{cfg: Config{OwnerID: fastOwner}, sessionID: "f", t: newFakePoolTransport()}
				victims := []*instance{slow, fast}
				if tc.fastFirst {
					victims = []*instance{fast, slow}
				}

				m.mu.Lock()
				m.starting = 1
				m.addPendingWriterLocked("caller")
				cleanup := m.trackCleanupLocked(victims, cover)
				m.mu.Unlock()

				done := make(chan struct{})
				go func() {
					defer close(done)
					cleanup()
				}()
				synctest.Wait()

				// Only slow is still exiting and the caller is blocked waiting
				// for it, so total charged global slots must drop from 2 to 1.
				if s := m.PoolStats(); s.Closing != 0 || s.Starting != 1 || s.Total() != 1 {
					t.Errorf("fast exit left extra global slot charged: %+v", s)
				}
				m.mu.Lock()
				if tc.sameOwner && m.pendingWriters["caller"] != 1 {
					t.Errorf("fast exit left extra owner slot charged: pending=%d", m.pendingWriters["caller"])
				}
				if !tc.sameOwner && m.pendingWriters[fastOwner] != 0 {
					t.Errorf("fast owner still charged: pending=%d", m.pendingWriters[fastOwner])
				}
				if !tc.sameOwner && m.pendingWriters[slowOwner] != 1 {
					t.Errorf("slow owner released early: pending=%d", m.pendingWriters[slowOwner])
				}
				m.mu.Unlock()

				close(resume)
				<-done

				m.mu.Lock()
				m.starting--
				m.releasePendingWriterLocked("caller")
				pending := len(m.pendingWriters)
				detached := len(m.detached)
				m.mu.Unlock()
				if s := m.PoolStats(); s.Total() != 0 || pending != 0 || detached != 0 {
					t.Errorf("leaked state after cleanup: stats=%+v pending=%d detached=%d", s, pending, detached)
				}
			})
		})
	}
}
