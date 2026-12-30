package runtimebackend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	acplauncher "github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	"github.com/agent-guide/agent-gateway/pkg/agent"
	builtinhost "github.com/agent-guide/agent-gateway/pkg/agent/builtin"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func inlineACPRuntime(cfg acpsession.Config) *agent.ACPRuntime {
	cfg = cfg.Clone()
	return &agent.ACPRuntime{
		Launcher: cfg.Launcher, CWD: cfg.CWD, AllowedRoots: cfg.AllowedRoots,
		DefaultModel: cfg.DefaultModel, Env: cfg.Env, ConfigOverrides: cfg.ConfigOverrides,
		IdleTTL: &cfg.IdleTTL, MaxInstances: cfg.MaxInstances, PermissionMode: cfg.PermissionMode,
	}
}

type captureACPRuntime struct {
	t     *testing.T
	owner string
	cfg   acpsession.Config
	req   acpsession.TurnRequest
}

type preNativeRegistrationACPRuntime struct {
	entered chan struct{}
	release chan struct{}
}

func (r *preNativeRegistrationACPRuntime) ServeConfiguredTurn(context.Context, string, acpsession.Config, acpsession.TurnRequest, acpsession.EventSink) error {
	close(r.entered)
	<-r.release
	return nil
}

func (*preNativeRegistrationACPRuntime) CancelRun(context.Context, string, string) error {
	return acpsession.ErrRunNotFound
}

func (r *captureACPRuntime) ServeConfiguredTurn(ctx context.Context, owner string, cfg acpsession.Config, req acpsession.TurnRequest, emit acpsession.EventSink) error {
	r.owner, r.cfg, r.req = owner, cfg, req
	ids, _ := agentexecution.IdentitiesFromContext(ctx)
	dims, _ := usage.DimensionsFromContext(ctx)
	if ids.AgentID != owner || ids.RunID == "" || dims.RunID != ids.RunID || dims.RuntimeType != agent.RuntimeTypeACP {
		r.t.Fatalf("ACP identity bridge ids=%+v dims=%+v", ids, dims)
	}
	if err := emit(acpsession.TurnEvent{Event: agentexecution.EventSession, SessionID: "native-session"}); err != nil {
		return err
	}
	if err := emit(acpsession.TurnEvent{Event: agentexecution.EventContent, Text: "answer"}); err != nil {
		return err
	}
	return emit(acpsession.TurnEvent{Event: agentexecution.EventDone, StopReason: "end_turn"})
}

func TestACPBackendTranslatesOptionsIntoIdentityFreeRuntime(t *testing.T) {
	config := acpsession.Config{
		Launcher: "opencode", CWD: "/workspace",
		AllowedRoots: []string{"/workspace"}, DefaultModel: "model-a", Env: map[string]string{"A": "B"},
		ConfigOverrides: map[string]string{"base": "true"}, PermissionMode: "interactive",
	}
	native := &captureACPRuntime{t: t}
	backend := NewACPBackend(native)
	a := agent.Agent{ID: "agent-1", Runtime: agent.Runtime{Type: agent.RuntimeTypeACP, ACP: inlineACPRuntime(config)}}
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	raw := json.RawMessage(`{"thread_id":"thread-1","cwd":"/workspace/repo","model":"model-b","fresh_session":true,"config_overrides":{"turn":"yes"}}`)
	req := agentexecution.TurnRequest{Input: "hello", SessionID: "session-1", Options: agentexecution.TurnOptions{Version: agentexecution.TurnOptionsVersionV1, Runtime: raw}}
	run, err := agentexecution.NewTurnSequencer(t.Context(), backend, a, req)
	if err != nil {
		t.Fatalf("NewTurnSequencer: %v", err)
	}
	req.RunID = run.RunID()
	ctx := usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{TraceID: "trace", SpanID: "span", AgentID: a.ID})
	var events []agentexecution.TurnEvent
	if _, err := run.ServeSegment(ctx, backend, a, req, func(ev agentexecution.TurnEvent) error { events = append(events, ev); return nil }); err != nil {
		t.Fatalf("ServeSegment: %v", err)
	}
	if native.owner != a.ID || native.cfg.Launcher != config.Launcher || native.cfg.CWD != config.CWD {
		t.Fatalf("native owner/config = %q %+v", native.owner, native.cfg)
	}
	if native.req.ThreadID != "thread-1" || native.req.SessionID != "" || native.req.CWD != "/workspace/repo" || native.req.Model != "model-b" || !native.req.FreshSession || native.req.ConfigOverrides["turn"] != "yes" {
		t.Fatalf("native request = %+v", native.req)
	}
	if len(events) != 3 || events[0].Sequence != 1 || events[2].Event != agentexecution.EventDone || events[2].RunID != req.RunID {
		t.Fatalf("common events = %+v", events)
	}
	var terminal struct {
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(events[2].Data, &terminal); err != nil || terminal.StopReason != "end_turn" {
		t.Fatalf("terminal data = %s, err=%v", events[2].Data, err)
	}
	config.Env["A"] = "changed"
	if native.cfg.Env["A"] != "B" {
		t.Fatal("runtime config aliases Agent definition map")
	}
	if _, err := backend.Capabilities(t.Context(), a); err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
}

func TestACPBusySessionIsRetryable(t *testing.T) {
	err := mapACPError(acpsession.ErrSessionBusy)
	if !errors.Is(err, agentexecution.ErrSessionBusy) || agentexecution.HTTPStatus(err) != 429 {
		t.Fatalf("busy session: %v, status %d", err, agentexecution.HTTPStatus(err))
	}
}

func TestACPBackendCancelBeforeNativeRegistrationIsRetryable(t *testing.T) {
	config := acpsession.Config{Launcher: "opencode", CWD: "/workspace", AllowedRoots: []string{"/workspace"}}
	native := &preNativeRegistrationACPRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	backend := NewACPBackend(native, RuntimeControls{Runs: agentexecution.NewRunRegistry()})
	a := agent.Agent{ID: "agent-1", Runtime: agent.Runtime{Type: agent.RuntimeTypeACP, ACP: inlineACPRuntime(config)}}
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	runID := "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	done := make(chan error, 1)
	go func() {
		done <- backend.ServeTurn(t.Context(), a, agentexecution.TurnRequest{
			RunID:   runID,
			Input:   "hello",
			Options: agentexecution.TurnOptions{Version: agentexecution.TurnOptionsVersionV1, Runtime: json.RawMessage(`{"thread_id":"thread-1"}`)},
		}, func(agentexecution.TurnEvent) error { return nil })
	}()
	select {
	case <-native.entered:
	case <-time.After(time.Second):
		t.Fatal("ServeConfiguredTurn was not entered")
	}
	_, err := backend.CancelRun(t.Context(), a, agentexecution.CancelRequest{RunID: runID, Mode: agentexecution.CancelModeForce})
	if !errors.Is(err, agentexecution.ErrBackendUnavailable) {
		t.Fatalf("pre-native cancellation error=%v, want backend_unavailable", err)
	}
	close(native.release)
	if err := <-done; err != nil {
		t.Fatalf("ServeTurn: %v", err)
	}
}

type checkpointBuiltinHost struct {
	t       *testing.T
	runID   string
	cursor  builtinhost.ContinuationCursor
	expired []string
}

type cancelOrderBuiltinHost struct {
	*checkpointBuiltinHost
	order []string
}

func (h *cancelOrderBuiltinHost) ExpirePermission(agentID, requestID string) bool {
	h.order = append(h.order, "expire")
	return h.checkpointBuiltinHost.ExpirePermission(agentID, requestID)
}

func (h *cancelOrderBuiltinHost) CancelRun(string, string, builtinhost.CancelMode) (bool, error) {
	h.order = append(h.order, "cancel")
	return false, nil
}

func (h *checkpointBuiltinHost) ExpirePermission(agentID, requestID string) bool {
	h.expired = append(h.expired, agentID+":"+requestID)
	return true
}

func (h *checkpointBuiltinHost) GuardContinuation(_, _, _ string, register func() error) error {
	return register()
}

func (h *checkpointBuiltinHost) LoadContinuationCursor(_ context.Context, a agent.Agent, requestID string) (builtinhost.ContinuationCursor, bool) {
	return h.cursor, a.ID == "a1" && requestID == "perm-1" && h.cursor.RunID != ""
}

func (h *checkpointBuiltinHost) StoreContinuationCursor(agentID, requestID string, cursor builtinhost.ContinuationCursor) bool {
	if agentID != "a1" || requestID != "perm-1" || cursor.RunID == "" {
		return false
	}
	h.cursor = cursor
	return true
}

func (h *checkpointBuiltinHost) ServeDefinition(ctx context.Context, a agent.Agent, req builtinhost.TurnRequest, emit builtinhost.EventSink) error {
	h.t.Helper()
	agentID := a.ID
	ids, ok := agentexecution.IdentitiesFromContext(ctx)
	if !ok || ids.AgentID != agentID || ids.RunID != req.RunID || ids.RuntimeType != agent.RuntimeTypeBuiltin {
		h.t.Fatalf("runtime identities = %+v, request = %+v", ids, req)
	}
	dims, ok := usage.DimensionsFromContext(ctx)
	if !ok || dims.AgentID != ids.AgentID || dims.RunID != ids.RunID || dims.RuntimeType != ids.RuntimeType {
		h.t.Fatalf("usage dimensions = %+v, identities = %+v", dims, ids)
	}
	if req.Permission == nil {
		h.runID = req.RunID
		if err := emit(builtinhost.TurnEvent{Event: builtinhost.EventSession, SessionID: "session-1"}); err != nil {
			return err
		}
		if err := emit(builtinhost.TurnEvent{Event: builtinhost.EventPermission, RequestID: "perm-1", SessionID: "session-1", Permission: &builtinhost.PendingPermissionView{Calls: []builtinhost.PendingPermissionCall{{ActionID: "call-1", ToolName: "fetch_doc"}}, ExpiresAt: time.Now().Add(time.Minute)}}); err != nil {
			return err
		}
		return emit(builtinhost.TurnEvent{Event: builtinhost.EventDone, RequestID: "perm-1", StopReason: builtinhost.StopReasonPermissionRequired})
	}
	if req.RunID != h.runID || req.Permission.RequestID != "perm-1" {
		h.t.Fatalf("resume request = %+v, want run %q permission perm-1", req, h.runID)
	}
	h.cursor = builtinhost.ContinuationCursor{}
	if err := emit(builtinhost.TurnEvent{Event: builtinhost.EventSession, SessionID: "session-1"}); err != nil {
		return err
	}
	if err := emit(builtinhost.TurnEvent{Event: builtinhost.EventContent, Text: "resumed"}); err != nil {
		return err
	}
	return emit(builtinhost.TurnEvent{Event: builtinhost.EventDone, StopReason: "end_turn"})
}

func TestBuiltinRunRecordsSegmentCancellation(t *testing.T) {
	broker := agentexecution.NewPermissionBroker()
	defer broker.Close(context.Background())
	runs := agentexecution.NewRunRegistry()
	backend := NewBuiltinBackend(&checkpointBuiltinHost{t: t}, RuntimeControls{Runs: runs, Permissions: broker})
	a := agent.Agent{ID: "a1", Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{}}}
	req := agentexecution.TurnRequest{Input: "hello"}
	seq, err := agentexecution.NewTurnSequencer(t.Context(), backend, a, req)
	if err != nil {
		t.Fatal(err)
	}
	var done agentexecution.TurnEvent
	_, err = seq.ServeSegment(t.Context(), backend, a, req, func(ev agentexecution.TurnEvent) error {
		if ev.Event == agentexecution.EventPermission {
			return context.Canceled
		}
		if ev.Event == agentexecution.EventDone {
			done = ev
		}
		return nil
	})
	if !errors.Is(err, agentexecution.ErrTurnCancelled) || !strings.Contains(string(done.Data), agentexecution.StopReasonCancelled) {
		t.Fatalf("segment err=%v, done=%s", err, done.Data)
	}
	got := runs.List(a.ID)
	if len(got) != 1 || got[0].State != agentexecution.RunStateCancelled || got[0].StopReason != agentexecution.StopReasonCancelled || len(broker.List(a.ID)) != 0 {
		t.Fatalf("runs=%+v, pending=%d", got, len(broker.List(a.ID)))
	}
}

func TestBuiltinBackendContinuationUsesCommonRunSequencer(t *testing.T) {
	host := &checkpointBuiltinHost{t: t}
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	backend := NewBuiltinBackend(host, RuntimeControls{Runs: agentexecution.NewRunRegistry(), Permissions: broker})
	a := agent.Agent{ID: "a1", Name: "A1", Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{}}}
	ctx := usage.ContextWithDimensions(t.Context(), usage.InteractionDimensions{TraceID: "trace-1", SpanID: "span-1"})
	var events []agentexecution.TurnEvent
	cursorVisibleAtDone := false
	sink := func(ev agentexecution.TurnEvent) error {
		events = append(events, ev)
		if ev.Event == agentexecution.EventDone && ev.RequestID == "perm-1" {
			cursor, err := backend.LoadContinuationCursor(ctx, a, "perm-1")
			cursorVisibleAtDone = err == nil && cursor.RunID == ev.RunID && cursor.NextSequence == ev.Sequence+1 && cursor.NextSegment == ev.SegmentIndex+1
		}
		return nil
	}

	fresh := agentexecution.TurnRequest{Input: "hello", SessionID: "session-1"}
	run, err := agentexecution.NewTurnSequencer(ctx, backend, a, fresh)
	if err != nil {
		t.Fatalf("NewTurnSequencer(fresh): %v", err)
	}
	fresh.RunID = run.RunID()
	if _, err := run.ServeSegment(ctx, backend, a, fresh, sink); err != nil {
		t.Fatalf("ServeSegment(fresh): %v", err)
	}

	resume := agentexecution.TurnRequest{SessionID: "session-1", Permission: &agentexecution.PermissionDecision{RequestID: "perm-1", Decisions: []agentexecution.PermissionActionDecision{{ActionID: "call-1", Outcome: "allow"}}}}
	restored, err := agentexecution.NewTurnSequencer(ctx, backend, a, resume)
	if err != nil {
		t.Fatalf("NewTurnSequencer(resume): %v", err)
	}
	resume.RunID = restored.RunID()
	if _, err := restored.ServeSegment(ctx, backend, a, resume, sink); err != nil {
		t.Fatalf("ServeSegment(resume): %v", err)
	}

	if len(events) != 6 {
		t.Fatalf("events = %d, want 6: %+v", len(events), events)
	}
	if !cursorVisibleAtDone {
		t.Fatal("permission continuation cursor was not visible before done reached the downstream sink")
	}
	for i, ev := range events {
		if ev.RunID != fresh.RunID || ev.Sequence != uint64(i+1) {
			t.Fatalf("event[%d] = %+v", i, ev)
		}
		wantSegment := uint32(0)
		if i >= 3 {
			wantSegment = 1
		}
		if ev.SegmentIndex != wantSegment {
			t.Fatalf("event[%d].segment = %d, want %d", i, ev.SegmentIndex, wantSegment)
		}
	}
	if _, err := agentexecution.NewTurnSequencer(ctx, backend, a, resume); !errors.Is(err, agentexecution.ErrPermissionNotFound) {
		t.Fatalf("second resume error = %v, want permission_not_found", err)
	}
}

func TestBuiltinExactRunCancelDrainsPermissionBeforeNativeCancel(t *testing.T) {
	host := &cancelOrderBuiltinHost{checkpointBuiltinHost: &checkpointBuiltinHost{t: t}}
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	backend := NewBuiltinBackend(host, RuntimeControls{Runs: agentexecution.NewRunRegistry(), Permissions: broker})
	a := agent.Agent{ID: "a1", Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{}}}
	runID := "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ctx := builtinBackendTestContext(t.Context(), a.ID, runID)
	if err := backend.ServeTurn(ctx, a, agentexecution.TurnRequest{RunID: runID, SessionID: "session-1", Input: "hello"}, func(agentexecution.TurnEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	result, err := backend.CancelRun(t.Context(), a, agentexecution.CancelRequest{RunID: runID, Mode: agentexecution.CancelModeForce})
	if err != nil || result.State != agentexecution.RunStateCancelled {
		t.Fatalf("cancel result=%+v err=%v", result, err)
	}
	if got := strings.Join(host.order, ","); got != "expire,cancel" {
		t.Fatalf("cancel order=%q, want expire,cancel", got)
	}
}

func stageBuiltinDecision(t *testing.T, b *BuiltinBackend, id, runID string) {
	t.Helper()
	token := "token-" + id
	b.storeBuiltinContinuation(token, builtinPermissionContinuation{agentID: "a1", runID: runID, requestID: id})
	if _, err := b.permissions.Register(agentexecution.PendingPermission{AgentID: "a1", RunID: runID, RequestID: id, RuntimeType: "builtin", ResumeMode: agentexecution.PermissionResumeNewStream}, token, b); err != nil {
		t.Fatal(err)
	}
	if err := b.permissions.Resolve(t.Context(), "a1", agentexecution.PermissionDecision{RequestID: id, Outcome: "cancel"}); err != nil {
		t.Fatal(err)
	}
}

func TestBuiltinPermissionShapeIsValidatedBeforeBrokerClaim(t *testing.T) {
	host := &checkpointBuiltinHost{t: t}
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	backend := NewBuiltinBackend(host, RuntimeControls{Permissions: broker})
	runID := "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	info := agentexecution.PendingPermission{
		RequestID: "perm-1", AgentID: "a1", RuntimeType: agent.RuntimeTypeBuiltin, RunID: runID,
		ResumeMode: agentexecution.PermissionResumeNewStream, Actions: []agentexecution.PermissionAction{{ActionID: "call-1"}}, ExpiresAt: time.Now().Add(time.Minute),
	}
	backend.storeBuiltinContinuation("cont-1", builtinPermissionContinuation{agentID: info.AgentID, runID: runID, requestID: info.RequestID})
	if _, err := broker.Register(info, "cont-1", backend); err != nil {
		t.Fatal(err)
	}
	err := broker.Resolve(t.Context(), info.AgentID, agentexecution.PermissionDecision{
		RequestID: info.RequestID, Decisions: []agentexecution.PermissionActionDecision{{ActionID: "unknown", Outcome: "allow"}},
	})
	if !errors.Is(err, agentexecution.ErrInvalidRequest) || len(broker.List(info.AgentID)) != 1 || len(backend.continuations) != 1 {
		t.Fatalf("invalid resolve: err=%v pending=%d continuations=%+v", err, len(broker.List(info.AgentID)), backend.continuations)
	}
	if err := broker.Resolve(t.Context(), info.AgentID, agentexecution.PermissionDecision{
		RequestID: info.RequestID, Decisions: []agentexecution.PermissionActionDecision{{ActionID: "call-1", Outcome: "allow"}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(broker.List(info.AgentID)) != 0 || backend.continuations["cont-1"].runID != runID {
		t.Fatalf("valid resolve: pending=%d continuations=%+v", len(broker.List(info.AgentID)), backend.continuations)
	}
}

func TestBuiltinDecidedPermissionIsScopedToRun(t *testing.T) {
	host := &checkpointBuiltinHost{t: t}
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	backend := NewBuiltinBackend(host, RuntimeControls{Permissions: broker})
	a := agent.Agent{ID: "a1", Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{}}}
	stageBuiltinDecision(t, backend, "perm-1", "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	err := backend.ServeTurn(t.Context(), a, agentexecution.TurnRequest{
		RunID:      "run-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Permission: &agentexecution.PermissionDecision{RequestID: "perm-1"},
	}, func(agentexecution.TurnEvent) error { return nil })
	if !errors.Is(err, agentexecution.ErrPermissionNotFound) || len(backend.continuations) != 1 {
		t.Fatalf("cross-run resume: err=%v continuations=%+v", err, backend.continuations)
	}
}

func TestBuiltinResumeMapsMissingRunToPermissionNotFound(t *testing.T) {
	host := &checkpointBuiltinHost{t: t}
	backend := NewBuiltinBackend(host, RuntimeControls{Runs: agentexecution.NewRunRegistry(), Permissions: agentexecution.NewPermissionBroker()})
	a := agent.Agent{ID: "a1", Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{}}}
	runID := "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	stageBuiltinDecision(t, backend, "perm-lost", runID)
	err := backend.ServeTurn(t.Context(), a, agentexecution.TurnRequest{
		RunID: runID, Permission: &agentexecution.PermissionDecision{RequestID: "perm-lost"},
	}, func(agentexecution.TurnEvent) error { return nil })
	if !errors.Is(err, agentexecution.ErrPermissionNotFound) {
		t.Fatalf("missing run resume error=%v", err)
	}
	if len(host.expired) != 1 || host.expired[0] != "a1:perm-lost" {
		t.Fatalf("expired continuations=%v", host.expired)
	}
	audits := backend.permissions.Audits(a.ID)
	if len(audits) != 2 || audits[1].Result != "continuation_lost" || audits[1].Source != "builtin_resume" {
		t.Fatalf("continuation audits=%+v", audits)
	}
}

func TestACPSummaryAndHealthDoNotReadServiceStore(t *testing.T) {
	backend := NewACPBackend(&captureACPRuntime{})
	a := agent.Agent{ID: "a1", Runtime: agent.Runtime{Type: agent.RuntimeTypeACP, ACP: &agent.ACPRuntime{Launcher: "codex", CWD: "/workspace"}}}
	if _, err := backend.RuntimeSummary(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Health(t.Context(), a); err != nil {
		t.Fatal(err)
	}
}

func TestACPPermissionActionsAreNormalized(t *testing.T) {
	payload := json.RawMessage(`{"toolCall":{"toolCallId":"tc-1","title":"Write file","rawInput":{"path":"a.txt"}},"options":[{"optionId":" allow-once ","kind":"allow_once","name":"Allow once"}]}`)
	actions := acpPermissionActions(payload)
	if len(actions) != 1 || actions[0].ActionID != "tc-1" || actions[0].Name != "Write file" {
		t.Fatalf("actions=%+v", actions)
	}
	options := acpPermissionOptions(payload)
	if len(options) != 1 || options[0].OptionID != " allow-once " || options[0].Kind != "allow_once" || options[0].Name != "Allow once" {
		t.Fatalf("options=%+v", options)
	}
	raw, err := json.Marshal(struct {
		Actions []agentexecution.PermissionAction `json:"actions"`
		Options []agentexecution.PermissionOption `json:"options"`
	}{actions, options})
	if err != nil || strings.Contains(string(raw), "rawInput") || strings.Contains(string(raw), "a.txt") {
		t.Fatalf("normalized actions leaked native input: %s, err=%v", raw, err)
	}
}

type permissionResolverStub struct {
	calls int
	err   error
}

func (r *permissionResolverStub) ResolvePermission(acpsession.PermissionDecision) error {
	r.calls++
	return r.err
}

func TestACPLostContinuationUsesSpecificAuditResult(t *testing.T) {
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	native := &permissionResolverStub{err: acpsession.ErrPermissionNotFound}
	backend := NewACPBackend(nil)
	info := agentexecution.PendingPermission{RequestID: "perm-lost", AgentID: "a1", RuntimeType: agent.RuntimeTypeACP, RunID: "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ExpiresAt: time.Now().Add(time.Minute)}
	backend.storeACPContinuation("cont-lost", acpPermissionContinuation{runtime: native, requestID: info.RequestID})
	if _, err := broker.Register(info, "cont-lost", backend); err != nil {
		t.Fatal(err)
	}
	err := broker.Resolve(agentexecution.WithPermissionSource(t.Context(), "agent_admin"), info.AgentID, agentexecution.PermissionDecision{RequestID: info.RequestID, Outcome: "cancelled"})
	if !errors.Is(err, agentexecution.ErrPermissionNotFound) {
		t.Fatalf("lost continuation error = %v", err)
	}
	audits := broker.Audits(info.AgentID)
	if len(audits) != 1 || audits[0].Result != "continuation_lost" || audits[0].Source != "agent_admin" {
		t.Fatalf("lost continuation audits = %+v", audits)
	}
}

func TestBuiltinPermissionRegistrationFailureRollsBackNativeContinuation(t *testing.T) {
	host := &checkpointBuiltinHost{t: t}
	broker := agentexecution.NewPermissionBroker()
	broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_setup"))
	backend := NewBuiltinBackend(host, RuntimeControls{Permissions: broker})
	a := agent.Agent{ID: "a1", Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{}}}
	runID := "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ctx := builtinBackendTestContext(t.Context(), a.ID, runID)
	err := backend.ServeTurn(ctx, a, agentexecution.TurnRequest{RunID: runID, SessionID: "session-1", Input: "hello"}, func(agentexecution.TurnEvent) error { return nil })
	if !errors.Is(err, agentexecution.ErrBackendUnavailable) {
		t.Fatalf("registration failure error = %v", err)
	}
	if len(host.expired) != 1 || host.expired[0] != "a1:perm-1" || len(backend.continuations) != 0 {
		t.Fatalf("rollback: expired=%v continuations=%v", host.expired, backend.continuations)
	}
}

func TestBuiltinPermissionDeliveryFailureRollsBackBothStores(t *testing.T) {
	for _, failedEvent := range []string{agentexecution.EventPermission, agentexecution.EventDone} {
		t.Run(failedEvent, func(t *testing.T) {
			runs := agentexecution.NewRunRegistry()
			host := &checkpointBuiltinHost{t: t}
			broker := agentexecution.NewPermissionBroker()
			t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
			backend := NewBuiltinBackend(host, RuntimeControls{Permissions: broker, Runs: runs})
			a := agent.Agent{ID: "a1", Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{}}}
			runID := "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			ctx := builtinBackendTestContext(t.Context(), a.ID, runID)
			deliveryErr := errors.New("client disconnected")
			err := backend.ServeTurn(ctx, a, agentexecution.TurnRequest{RunID: runID, SessionID: "session-1", Input: "hello"}, func(ev agentexecution.TurnEvent) error {
				if ev.Event == failedEvent {
					return deliveryErr
				}
				return nil
			})
			if !errors.Is(err, deliveryErr) {
				t.Fatalf("delivery failure error = %v", err)
			}
			if len(host.expired) != 1 || len(broker.List(a.ID)) != 0 || len(backend.continuations) != 0 {
				t.Fatalf("delivery rollback: expired=%v pending=%v continuations=%v", host.expired, broker.List(a.ID), backend.continuations)
			}
			if got := runs.List(a.ID); len(got) != 1 || got[0].State != agentexecution.RunStateFailed {
				t.Fatalf("delivery failure left runs=%+v", got)
			}
		})
	}
}

func TestBuiltinShutdownDrainsPendingAndDecidedPermissions(t *testing.T) {
	oldBroker := agentexecution.NewPermissionBroker()
	host := &checkpointBuiltinHost{t: t}
	backend := NewBuiltinBackend(host, RuntimeControls{Permissions: oldBroker})
	runID := "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	backend.storeBuiltinContinuation("cont-pending", builtinPermissionContinuation{agentID: "a1", runID: runID, requestID: "perm-pending"})
	if _, err := oldBroker.Register(agentexecution.PendingPermission{RequestID: "perm-pending", AgentID: "a1", RuntimeType: agent.RuntimeTypeBuiltin, ResumeMode: agentexecution.PermissionResumeNewStream, RunID: runID, ExpiresAt: time.Now().Add(time.Hour)}, "cont-pending", backend); err != nil {
		t.Fatal(err)
	}
	stageBuiltinDecision(t, backend, "perm-decided", runID)
	oldBroker.Close(agentexecution.WithPermissionSource(context.Background(), "process_shutdown"))
	if len(host.expired) != 2 || len(oldBroker.List("a1")) != 0 {
		t.Fatalf("reset cleanup: expired=%v pending=%v", host.expired, oldBroker.List("a1"))
	}
	if _, err := oldBroker.Register(agentexecution.PendingPermission{RequestID: "perm-late", AgentID: "a1", RuntimeType: agent.RuntimeTypeBuiltin, ResumeMode: agentexecution.PermissionResumeNewStream, RunID: runID, ExpiresAt: time.Now().Add(time.Hour)}, "cont-late", backend); !errors.Is(err, agentexecution.ErrBackendUnavailable) {
		t.Fatalf("old broker accepted late registration: %v", err)
	}
	audits := oldBroker.Audits("a1")
	if len(audits) != 3 || audits[1].Source != "process_shutdown" || audits[1].Result != "cancelled" || audits[2].Result != "cancelled" {
		t.Fatalf("reset audits = %+v", audits)
	}
}

func builtinBackendTestContext(ctx context.Context, agentID, runID string) context.Context {
	ctx = agentexecution.WithIdentities(ctx, agentexecution.Identities{AgentID: agentID, RuntimeType: agent.RuntimeTypeBuiltin, RunID: runID})
	return usage.ContextWithDimensions(ctx, usage.InteractionDimensions{AgentID: agentID, RuntimeType: agent.RuntimeTypeBuiltin, RunID: runID})
}

func TestACPPermissionShapeIsValidatedBeforeBrokerClaim(t *testing.T) {
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	native := &permissionResolverStub{}
	backend := NewACPBackend(nil)
	info := agentexecution.PendingPermission{
		RequestID: "perm-acp", AgentID: "a1", RuntimeType: agent.RuntimeTypeACP,
		RunID: "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ExpiresAt: time.Now().Add(time.Minute),
		Options: []agentexecution.PermissionOption{{OptionID: " allow-once ", Kind: "allow_once", Name: "Allow once"}},
	}
	backend.storeACPContinuation("cont-acp", acpPermissionContinuation{runtime: native, requestID: info.RequestID})
	if _, err := broker.Register(info, "cont-acp", backend); err != nil {
		t.Fatal(err)
	}
	err := broker.Resolve(agentexecution.WithPermissionSource(t.Context(), "test"), "a1", agentexecution.PermissionDecision{RequestID: info.RequestID, Outcome: "selected", OptionID: "allow-once"})
	if !errors.Is(err, agentexecution.ErrInvalidRequest) || native.calls != 0 || len(broker.List("a1")) != 1 {
		t.Fatalf("invalid resolve: err=%v calls=%d pending=%d", err, native.calls, len(broker.List("a1")))
	}
	if err := broker.Resolve(t.Context(), "a1", agentexecution.PermissionDecision{RequestID: info.RequestID, Outcome: "selected", OptionID: " allow-once "}); err != nil {
		t.Fatal(err)
	}
	if native.calls != 1 || len(broker.List("a1")) != 0 {
		t.Fatalf("valid resolve: calls=%d pending=%d", native.calls, len(broker.List("a1")))
	}
}

func TestRuntimeBackendRejectsForeignOptionsAndDisabledAgent(t *testing.T) {
	backend := NewBuiltinBackend(&checkpointBuiltinHost{t: t})
	a := agent.Agent{ID: "a1", Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{}}}
	err := backend.ServeTurn(t.Context(), a, agentexecution.TurnRequest{Options: agentexecution.TurnOptions{Runtime: json.RawMessage(`{"cwd":"/tmp"}`)}}, func(agentexecution.TurnEvent) error { return nil })
	if !errors.Is(err, agentexecution.ErrUnsupportedOption) {
		t.Fatalf("foreign option error = %v", err)
	}
	a.Disabled = true
	if _, err := backend.Capabilities(t.Context(), a); !errors.Is(err, agentexecution.ErrAgentDisabled) {
		t.Fatalf("disabled capabilities error = %v", err)
	}
}

type hitlAgentSource struct{ a agent.Agent }

func (s hitlAgentSource) Get(_ context.Context, id string) (agent.Agent, error) {
	if id != s.a.ID {
		return agent.Agent{}, agent.ErrAgentNotConfigured
	}
	return s.a, nil
}

type hitlModelResolver struct {
	model einomodel.ToolCallingChatModel
}

func (r hitlModelResolver) ResolveChatModel(context.Context, string, string, bool) (einomodel.ToolCallingChatModel, error) {
	return r.model, nil
}

type hitlModel struct {
	mu    sync.Mutex
	calls int
	tools []*schema.ToolInfo
}

func (m *hitlModel) Generate(_ context.Context, input []*schema.Message, _ ...einomodel.Option) (*schema.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := input[len(input)-1]
	if last.Role == schema.Tool {
		return schema.AssistantMessage("result: "+last.Content, nil), nil
	}
	m.calls++
	return schema.AssistantMessage("", []schema.ToolCall{{ID: fmt.Sprintf("call-%d", m.calls), Type: "function", Function: schema.FunctionCall{Name: "fetch_doc", Arguments: `{"id":"x"}`}}}), nil
}

func (m *hitlModel) Stream(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	reader, writer := schema.Pipe[*schema.Message](1)
	writer.Send(msg, nil)
	writer.Close()
	return reader, nil
}

func (m *hitlModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	m.tools = tools
	return m, nil
}

type hitlTools struct{ calls int }

func (t *hitlTools) Acquire(context.Context, string) (execution.Lease, error) {
	return hitlLease{t}, nil
}

type hitlLease struct{ t *hitlTools }

func (l hitlLease) Descriptor() execution.Descriptor {
	return execution.Descriptor{ConnectorID: "tools", Type: "mcp"}
}
func (l hitlLease) Close() error { return nil }
func (l hitlLease) ListTools(context.Context) (execution.ToolCatalog, error) {
	return execution.ToolCatalog{Tools: []*sdk.Tool{{Name: "fetch_doc", Description: "Fetch", InputSchema: map[string]any{"type": "object"}}}}, nil
}
func (l hitlLease) CallTool(context.Context, execution.ToolCall) (execution.CallOutcome, error) {
	l.t.calls++
	return execution.CallOutcome{Result: &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "tool output"}}}}, nil
}

func TestBuiltinBackendRealCheckpointResumePreservesCommonSequenceAndSpanLink(t *testing.T) {
	a := agent.Agent{
		ID: "gated", Name: "Gated", UpdatedAt: time.Now().UTC(),
		Runtime: agent.Runtime{Type: agent.RuntimeTypeBuiltin, Builtin: &agent.BuiltinRuntime{
			Model:       agent.BuiltinModel{LLMRouteID: "chat-main"},
			Topology:    agent.BuiltinTopology{Kind: agent.TopologyKindSingle},
			Tools:       []agent.BuiltinToolSelection{{ConnectorID: "docs", Tools: []string{"fetch_doc"}}},
			Permissions: &agent.BuiltinPermissions{Mode: agent.PermissionModeInteractive},
		}},
		Routes:    agent.Routes{LLMRouteIDs: []string{"chat-main"}},
		Resources: agent.Resources{ConnectorIDs: []string{"docs"}},
	}
	usageSink := &usage.InMemorySink{}
	observer := usage.NewObserver(usageSink)
	host := builtinhost.NewHost(builtinhost.Config{
		Agents: hitlAgentSource{a: a}, Models: hitlModelResolver{model: &hitlModel{}},
		Tools: &hitlTools{}, Observer: observer,
	})
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	backend := NewBuiltinBackend(host, RuntimeControls{Runs: agentexecution.NewRunRegistry(), Permissions: broker})
	var events []agentexecution.TurnEvent
	eventSink := func(ev agentexecution.TurnEvent) error { events = append(events, ev); return nil }

	freshSpan, freshCtx := observer.Begin(t.Context(), usage.InteractionDimensions{
		TraceID: "11111111111111111111111111111111", SpanID: "2222222222222222",
		RouteID: "builtin:gated:turn", RouteKind: "builtin", AgentID: a.ID, RuntimeType: agent.RuntimeTypeBuiltin,
	})
	fresh := agentexecution.TurnRequest{Input: "do it"}
	run, err := agentexecution.NewTurnSequencer(freshCtx, backend, a, fresh)
	if err != nil {
		t.Fatalf("fresh sequencer: %v", err)
	}
	fresh.RunID = run.RunID()
	if _, err := run.ServeSegment(freshCtx, backend, a, fresh, eventSink); err != nil {
		t.Fatalf("fresh segment: %v", err)
	}
	freshSpan.Finish(usage.InteractionOutcome{Success: true, StatusCode: 200})
	var permission agentexecution.TurnEvent
	for _, ev := range events {
		if ev.Event == agentexecution.EventPermission {
			permission = ev
		}
	}
	if permission.RequestID == "" || permission.SessionID == "" {
		t.Fatalf("permission event = %+v", permission)
	}
	var payload struct {
		Calls []struct {
			ActionID string `json:"action_id"`
		} `json:"calls"`
	}
	if err := json.Unmarshal(permission.Data, &payload); err != nil || len(payload.Calls) != 1 {
		t.Fatalf("permission payload = %s, err=%v", permission.Data, err)
	}
	badResume := agentexecution.TurnRequest{SessionID: permission.SessionID, Permission: &agentexecution.PermissionDecision{RequestID: permission.RequestID, Outcome: "invalid"}}
	badRun, err := agentexecution.NewTurnSequencer(freshCtx, backend, a, badResume)
	if err != nil {
		t.Fatalf("bad resume sequencer: %v", err)
	}
	badResume.RunID = badRun.RunID()
	if result, err := badRun.ServeSegment(freshCtx, backend, a, badResume, eventSink); !errors.Is(err, agentexecution.ErrInvalidRequest) || result.Started {
		t.Fatalf("bad resume result=%+v err=%v, want pre-stream invalid_request", result, err)
	}

	resumeSpan, resumeCtx := observer.Begin(t.Context(), usage.InteractionDimensions{
		TraceID: "33333333333333333333333333333333", SpanID: "4444444444444444",
		RouteID: "builtin:gated:turn", RouteKind: "builtin", AgentID: a.ID, RuntimeType: agent.RuntimeTypeBuiltin,
	})
	resume := agentexecution.TurnRequest{SessionID: permission.SessionID, Permission: &agentexecution.PermissionDecision{
		RequestID: permission.RequestID, Decisions: []agentexecution.PermissionActionDecision{{ActionID: payload.Calls[0].ActionID, Outcome: "allow"}},
	}}
	restored, err := agentexecution.NewTurnSequencer(resumeCtx, backend, a, resume)
	if err != nil {
		t.Fatalf("resume sequencer: %v", err)
	}
	resume.RunID = restored.RunID()
	if _, err := restored.ServeSegment(resumeCtx, backend, a, resume, eventSink); err != nil {
		t.Fatalf("resume segment: %v", err)
	}
	resumeSpan.Finish(usage.InteractionOutcome{Success: true, StatusCode: 200})

	for index, ev := range events {
		if ev.RunID != fresh.RunID || ev.Sequence != uint64(index+1) {
			t.Fatalf("event[%d] = %+v", index, ev)
		}
		if index > 0 && ev.Sequence <= events[index-1].Sequence {
			t.Fatalf("non-monotonic events: %+v", events)
		}
	}
	if events[len(events)-1].SegmentIndex != 1 {
		t.Fatalf("last segment = %d, want 1", events[len(events)-1].SegmentIndex)
	}
	var resumed usage.BuiltinUsageEvent
	inner := map[string]bool{}
	for _, raw := range usageSink.Events {
		switch ev := raw.(type) {
		case usage.BuiltinUsageEvent:
			if ev.Operation == "resume" {
				resumed = ev
			}
		case usage.LLMUsageEvent:
			if ev.TraceID == "33333333333333333333333333333333" && ev.RunID == fresh.RunID {
				inner["llm"] = true
			}
		case usage.MCPUsageEvent:
			if ev.TraceID == "33333333333333333333333333333333" && ev.RunID == fresh.RunID {
				inner["mcp"] = true
			}
		}
	}
	if resumed.RunID != fresh.RunID || resumed.LinkTraceID != "11111111111111111111111111111111" || resumed.LinkSpanID != "2222222222222222" {
		t.Fatalf("resumed usage = %+v", resumed)
	}
	if !inner["llm"] || !inner["mcp"] {
		t.Fatalf("resumed inner usage = %v", inner)
	}
}

type retireRecordingACPRuntime struct {
	captureACPRuntime
	retirements []string
}

type expiryRecordingResolver struct {
	mu      sync.Mutex
	expired int
}

func (*expiryRecordingResolver) ValidateContinuationDecision(string, agentexecution.PendingPermission, agentexecution.PermissionDecision) error {
	return nil
}

func (*expiryRecordingResolver) ResolveContinuation(context.Context, string, agentexecution.PermissionDecision, time.Time) error {
	return nil
}

func (r *expiryRecordingResolver) ExpireContinuation(context.Context, string) error {
	r.mu.Lock()
	r.expired++
	r.mu.Unlock()
	return nil
}

func (r *expiryRecordingResolver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.expired
}

func (r *retireRecordingACPRuntime) RetireOwner(ownerID, keep string) int {
	r.retirements = append(r.retirements, ownerID+"|"+keep)
	return 0
}

func (r *retireRecordingACPRuntime) RetireOwnerDeferred(ownerID, keep string) (int, func()) {
	r.retirements = append(r.retirements, ownerID+"|"+keep)
	return 0, func() {}
}

func TestACPRefreshTracksEffectiveLaunchSettings(t *testing.T) {
	native := &retireRecordingACPRuntime{}
	backend := NewACPBackend(native)
	cfg := &agent.ACPRuntime{Launcher: "codex", CWD: t.TempDir()}
	a := agent.Agent{ID: "agent-1", Runtime: agent.Runtime{Type: agent.RuntimeTypeACP, ACP: cfg}}
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	initial, err := backend.agentRuntimeConfig(a.ID)
	if err != nil || initial.config.Command != "codex-acp" {
		t.Fatalf("initial command = %q, err = %v", initial.config.Command, err)
	}

	backend.launchers["codex"] = acplauncher.Launcher{Command: "/usr/local/bin/codex-acp", Args: []string{"--profile", "work"}}
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	updated, err := backend.agentRuntimeConfig(a.ID)
	if err != nil || len(native.retirements) != 2 || native.retirements[1] != a.ID+"|"+updated.fingerprint ||
		updated.fingerprint == initial.fingerprint ||
		!slices.Equal(updated.config.Args, backend.launchers["codex"].Args) {
		t.Fatalf("updated launcher arguments = %v, retirements = %v, err = %v", updated.config.Args, native.retirements, err)
	}

	cfg.Args = []string{"--setting", "two words", ""}
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	custom, err := backend.agentRuntimeConfig(a.ID)
	want := []string{"--profile", "work", "--setting", "two words", ""}
	if err != nil || !slices.Equal(custom.config.Args, want) || custom.fingerprint == updated.fingerprint ||
		len(native.retirements) != 3 || native.retirements[2] != a.ID+"|"+custom.fingerprint {
		t.Fatalf("custom arguments = %v, retirements = %v, err = %v", custom.config.Args, native.retirements, err)
	}
	cfg.Args[1] = "changed"
	base := backend.launchers["codex"]
	if custom.config.Args[3] != "two words" || !slices.Equal(base.Args, []string{"--profile", "work"}) {
		t.Fatalf("custom arguments = %v, shared arguments = %v", custom.config.Args, base.Args)
	}

	cfg.Launcher = "unknown"
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	if _, err := backend.agentRuntimeConfig(a.ID); !errors.Is(err, agentexecution.ErrBackendUnavailable) ||
		len(native.retirements) != 4 || native.retirements[3] != a.ID+"|" {
		t.Fatalf("unknown launcher retained an accepted fingerprint: %v, err = %v", native.retirements, err)
	}
}

func TestACPRefreshRuntimeConfigsIsAtomicAndRetiresFingerprints(t *testing.T) {
	config := acpsession.Config{
		Launcher: "opencode", CWD: "/workspace",
		AllowedRoots: []string{"/workspace"}, DefaultModel: "model-a",
	}
	native := &retireRecordingACPRuntime{captureACPRuntime: captureACPRuntime{t: t}}
	permissions := agentexecution.NewPermissionBroker()
	defer permissions.Close(context.Background())
	backend := NewACPBackend(native, RuntimeControls{Permissions: permissions})
	a := agent.Agent{ID: "agent-1", Runtime: agent.Runtime{Type: agent.RuntimeTypeACP, ACP: inlineACPRuntime(config)}}

	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	if len(native.retirements) != 1 {
		t.Fatalf("initial refresh did not establish the accepted owner fingerprint: %v", native.retirements)
	}
	entry, err := backend.agentRuntimeConfig(a.ID)
	if err != nil || entry.config.DefaultModel != "model-a" {
		t.Fatalf("snapshot entry = %+v, err=%v", entry, err)
	}

	// Mutating the caller-owned Agent object without a definition refresh must
	// not alias or change the published snapshot.
	a.Runtime.ACP.DefaultModel = "model-b"
	permissionResolver := &expiryRecordingResolver{}
	if _, err := permissions.Register(agentexecution.PendingPermission{
		RequestID: "perm-1", AgentID: a.ID, RuntimeType: agent.RuntimeTypeACP,
		RunID: "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", TTL: time.Minute,
	}, "cont-1", permissionResolver); err != nil {
		t.Fatalf("register permission: %v", err)
	}
	stale, err := backend.agentRuntimeConfig(a.ID)
	if err != nil || stale.config.DefaultModel != "model-a" {
		t.Fatalf("snapshot changed without refresh: %+v, err=%v", stale, err)
	}

	// One refresh atomically replaces the snapshot and retires the prior
	// fingerprint, keeping only the new one.
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	fresh, err := backend.agentRuntimeConfig(a.ID)
	if err != nil || fresh.config.DefaultModel != "model-b" {
		t.Fatalf("snapshot after refresh = %+v, err=%v", fresh, err)
	}
	if len(native.retirements) != 2 || native.retirements[1] != "agent-1|"+fresh.fingerprint {
		t.Fatalf("retirements = %v, want refreshed keep=%s", native.retirements, fresh.fingerprint)
	}
	if got := permissions.List(a.ID); len(got) != 0 || permissionResolver.count() != 1 {
		t.Fatalf("retired fingerprint left permission claimable: pending=%v expired=%d", got, permissionResolver.count())
	}

	// Disabled is management state rather than part of acpsession.Config, but its
	// transition still retires every Agent-owned instance and rejects execution.
	a.Disabled = true
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	if _, err := backend.Capabilities(t.Context(), a); !errors.Is(err, agentexecution.ErrAgentDisabled) {
		t.Fatalf("disabled capabilities error = %v", err)
	}
	if len(native.retirements) != 3 || native.retirements[2] != "agent-1|" {
		t.Fatalf("disabled retirements = %v, want retire-all", native.retirements)
	}

	// Invalid inline config remains diagnosable while accepting no fingerprint.
	a.Disabled = false
	a.Runtime.ACP = &agent.ACPRuntime{}
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	summary, err := backend.RuntimeSummary(t.Context(), a)
	if err != nil || summary.Healthy || summary.State != agentexecution.RuntimeStateUnhealthy || !strings.Contains(string(summary.Details), "config_missing") {
		t.Fatalf("missing-config summary = %+v, err=%v", summary, err)
	}
	if len(native.retirements) != 4 || native.retirements[3] != "agent-1|" {
		t.Fatalf("missing-config retirements = %v, want retire-all", native.retirements)
	}

	// Removing the agent retires every owner instance and drops the entry.
	backend.RefreshRuntimeConfigs(t.Context(), nil)
	if _, err := backend.agentRuntimeConfig(a.ID); !errors.Is(err, agentexecution.ErrBackendUnavailable) {
		t.Fatalf("removed agent config error = %v, want backend_unavailable", err)
	}
	if len(native.retirements) != 5 || native.retirements[4] != "agent-1|" {
		t.Fatalf("retirements = %v, want trailing retire-all", native.retirements)
	}
}

type acpHandshakeRuntime struct {
	captureACPRuntime
	sessionCapabilities acpsession.SessionCapabilities
	observed            bool
}

func (r *acpHandshakeRuntime) ConfiguredSessionCapabilities(string, string) (acpsession.SessionCapabilities, bool) {
	return r.sessionCapabilities, r.observed
}

func TestACPSessionCapabilitiesReflectHandshake(t *testing.T) {
	native := &acpHandshakeRuntime{}
	backend := NewACPBackend(native)
	a := agent.Agent{ID: "worker", Runtime: agent.Runtime{
		Type: agent.RuntimeTypeACP,
		ACP:  &agent.ACPRuntime{Launcher: "codex", CWD: t.TempDir()},
	}}
	backend.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
	for _, test := range []struct {
		name     string
		observed bool
		native   acpsession.SessionCapabilities
		want     agentexecution.SessionCapabilities
	}{
		{name: "pending", want: agentexecution.SessionCapabilities{DiscoveryPending: true}},
		{name: "confirmed absent", observed: true},
		{name: "list only", observed: true, native: acpsession.SessionCapabilities{List: true}, want: agentexecution.SessionCapabilities{List: true}},
		{name: "load only", observed: true, native: acpsession.SessionCapabilities{Load: true}, want: agentexecution.SessionCapabilities{Resume: true, Transcript: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			native.observed, native.sessionCapabilities = test.observed, test.native
			got, err := backend.Capabilities(t.Context(), a)
			if err != nil || !got.Executable || got.Sessions != test.want {
				t.Fatalf("capabilities = %+v, err=%v, want sessions %+v", got, err, test.want)
			}
		})
	}
}
