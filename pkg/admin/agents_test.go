package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	runtimebackend "github.com/agent-guide/agent-gateway/pkg/agent/runtimebackend"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
)

func TestAgentViewExposesNonExecutableRuntime(t *testing.T) {
	h := &Handler{}
	a := agentpkg.Agent{
		ID: "http-agent", Name: "HTTP Agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/.well-known/agent-card.json", Protocol: "a2a"}},
	}

	view := h.agentView(t.Context(), a, "config_store")
	if view.RuntimeStatus == nil || view.RuntimeStatus.State != agentexecution.RuntimeStateNotExecutable {
		t.Fatalf("runtime status = %#v, want not_executable", view.RuntimeStatus)
	}
	if view.Capabilities == nil || view.Capabilities.Executable {
		t.Fatalf("capabilities = %#v, want executable=false", view.Capabilities)
	}
}

func TestAgentViewExposesHTTPRuntimeReadiness(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/card" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"name":"Remote","description":"","version":"1","capabilities":{"streaming":true},"defaultInputModes":["text/plain"],"defaultOutputModes":["text/plain"],"skills":[],"supportedInterfaces":[{"url":%q,"protocolBinding":"JSONRPC","protocolVersion":"1.0"}]}`, server.URL+"/a2a")
	}))
	defer server.Close()

	agent := agentpkg.Agent{ID: "remote", Name: "Remote", Runtime: agentpkg.Runtime{
		Type: agentpkg.RuntimeTypeHTTP,
		HTTP: &agentpkg.HTTPRuntime{CardURL: server.URL + "/card", Protocol: "a2a"},
	}}
	manager := runtimebackend.NewHTTPRuntimeManager(nil, nil, server.Client(), nil)
	manager.RefreshRuntimeConfigs(t.Context(), []agentpkg.Agent{agent})
	backend := runtimebackend.NewHTTPBackend(manager)
	registry := agentexecution.NewRegistry()
	if err := registry.Register(backend); err != nil {
		t.Fatal(err)
	}
	view := (&Handler{runtimeRegistry: registry}).agentView(t.Context(), agent, "config_store")
	if view.Capabilities == nil || !view.Capabilities.Executable || !view.Capabilities.Turn.Streaming {
		t.Fatalf("capabilities = %#v", view.Capabilities)
	}
	if view.RuntimeStatus == nil || view.RuntimeStatus.State != agentexecution.RuntimeStateReady || !view.RuntimeStatus.Healthy {
		t.Fatalf("runtime status = %#v", view.RuntimeStatus)
	}
}

func TestAgentViewRetainsNotReadyHTTPRuntimeStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	agent := agentpkg.Agent{ID: "remote", Name: "Remote", Runtime: agentpkg.Runtime{
		Type: agentpkg.RuntimeTypeHTTP,
		HTTP: &agentpkg.HTTPRuntime{CardURL: server.URL, Protocol: "a2a"},
	}}
	manager := runtimebackend.NewHTTPRuntimeManager(nil, nil, server.Client(), nil)
	manager.RefreshRuntimeConfigs(t.Context(), []agentpkg.Agent{agent})
	backend := runtimebackend.NewHTTPBackend(manager)
	registry := agentexecution.NewRegistry()
	if err := registry.Register(backend); err != nil {
		t.Fatal(err)
	}
	view := (&Handler{runtimeRegistry: registry}).agentView(t.Context(), agent, "config_store")
	if view.Capabilities == nil || view.Capabilities.Executable {
		t.Fatalf("capabilities = %#v", view.Capabilities)
	}
	if view.RuntimeStatus == nil || view.RuntimeStatus.State != agentexecution.RuntimeStateUnhealthy || view.RuntimeStatus.Healthy {
		t.Fatalf("runtime status = %#v", view.RuntimeStatus)
	}
}

type permissionResponseBackend struct{ resolved bool }

func (*permissionResponseBackend) RuntimeType() string { return agentpkg.RuntimeTypeBuiltin }
func (*permissionResponseBackend) Capabilities(context.Context, agentpkg.Agent) (agentexecution.Capabilities, error) {
	return agentexecution.Capabilities{Permissions: agentexecution.PermissionCapabilities{Interactive: true, ResumeMode: agentexecution.PermissionResumeNewStream}}, nil
}
func (*permissionResponseBackend) ServeTurn(context.Context, agentpkg.Agent, agentexecution.TurnRequest, agentexecution.EventSink) error {
	return nil
}
func (b *permissionResponseBackend) ResolvePermission(context.Context, agentpkg.Agent, agentexecution.PermissionDecision) error {
	b.resolved = true
	return nil
}

type retryableCancelBackend struct{}

func (*retryableCancelBackend) RuntimeType() string { return agentpkg.RuntimeTypeBuiltin }
func (*retryableCancelBackend) Capabilities(context.Context, agentpkg.Agent) (agentexecution.Capabilities, error) {
	return agentexecution.Capabilities{Cancellation: agentexecution.CancelCapabilities{Force: true}}, nil
}
func (*retryableCancelBackend) ServeTurn(context.Context, agentpkg.Agent, agentexecution.TurnRequest, agentexecution.EventSink) error {
	return nil
}
func (*retryableCancelBackend) CancelRun(context.Context, agentpkg.Agent, agentexecution.CancelRequest) (agentexecution.CancelResult, error) {
	return agentexecution.CancelResult{}, agentexecution.NewError(agentexecution.ErrorBackendUnavailable, "run cancellation is not ready; retry")
}

type claimedAuditContinuation struct{}

func (claimedAuditContinuation) ValidateContinuationDecision(string, agentexecution.PendingPermission, agentexecution.PermissionDecision) error {
	return nil
}
func (claimedAuditContinuation) ResolveContinuation(context.Context, string, agentexecution.PermissionDecision, time.Time) error {
	return nil
}
func (claimedAuditContinuation) ExpireContinuation(context.Context, string) error { return nil }

func TestAgentUpdatePreservesReplacementWork(t *testing.T) {
	builtin := agentpkg.Agent{ID: "worker", Name: "Worker", Runtime: agentpkg.Runtime{
		Type: agentpkg.RuntimeTypeBuiltin, Builtin: &agentpkg.BuiltinRuntime{Model: agentpkg.BuiltinModel{LLMRouteID: "r", Model: "m"}},
	}, Routes: agentpkg.Routes{LLMRouteIDs: []string{"r"}}}
	acp := agentpkg.Agent{ID: "worker", Name: "Worker", Runtime: agentpkg.Runtime{
		Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{Launcher: "codex", CWD: "/tmp", AllowedRoots: []string{"/tmp"}},
	}}
	for _, tc := range []struct{ old, next agentpkg.Agent }{{builtin, acp}, {acp, builtin}} {
		t.Run(tc.old.Runtime.Type+"-to-"+tc.next.Runtime.Type, func(t *testing.T) {
			testAgentReplacement(t, tc.old, tc.next)
		})
	}
}

func testAgentReplacement(t *testing.T, old, next agentpkg.Agent) {
	manager := agentpkg.NewManager(newAgentConfigStore())
	if err := manager.Create(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	runs := agentexecution.NewRunRegistry()
	broker := agentexecution.NewPermissionBroker()
	register := func(runtime, run, request string) {
		t.Helper()
		if err := runs.Begin(old.ID, runtime, run, "", func(context.Context, agentexecution.CancelMode) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := broker.Register(agentexecution.PendingPermission{
			AgentID: old.ID, RuntimeType: runtime, RunID: run, RequestID: request,
		}, "token-"+request, claimedAuditContinuation{}); err != nil {
			t.Fatal(err)
		}
	}
	const oldRun = "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const newRun = "run-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// Dispatch the replacement as soon as it becomes visible, before either
	// runtime's deferred cleanup or the Admin response.
	manager.AddDefinitionListener(func(context.Context, []agentpkg.Agent) agentpkg.DefinitionCommit {
		return func() agentpkg.DefinitionCleanup {
			return func(context.Context) { register(next.Runtime.Type, newRun, "new") }
		}
	})
	registry := agentexecution.NewRegistry()
	set, err := runtimebackend.Assemble(t.Context(), runtimebackend.AssemblyOptions{
		Agents: manager, Registry: registry, Controls: runtimebackend.RuntimeControls{Runs: runs, Permissions: broker},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer set.CloseContext(context.Background())
	defer broker.Close(context.Background())
	register(old.Runtime.Type, oldRun, "old")

	h := Handler{agentManager: manager, runtimeRegistry: registry, runRegistry: runs, permissionBroker: broker}
	body, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "/admin/agents/worker", strings.NewReader(string(body)))
	req.SetPathValue("id", old.ID)
	rec := httptest.NewRecorder()
	h.handleUpdateAgent(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if got := broker.List(old.ID); len(got) != 1 || got[0].RequestID != "new" {
		t.Errorf("pending permissions after replacement: %v", got)
	}
	states := map[string]agentexecution.RunState{}
	for _, run := range runs.List(old.ID) {
		states[run.RunID] = run.State
	}
	if states[oldRun] != agentexecution.RunStateCancelled || states[newRun] != agentexecution.RunStateRunning {
		t.Errorf("run states after replacement: %v", states)
	}
}

func TestResolveBuiltinAgentPermissionRequiresNewStreamResume(t *testing.T) {
	store := newAgentConfigStore()
	a := &agentpkg.Agent{ID: "a1", Name: "A1", Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeBuiltin, Builtin: &agentpkg.BuiltinRuntime{}}}
	if err := store.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	backend := &permissionResponseBackend{}
	registry := agentexecution.NewRegistry()
	if err := registry.Register(backend); err != nil {
		t.Fatal(err)
	}
	h := &Handler{agentManager: agentpkg.NewManager(store), runtimeRegistry: registry}
	submit := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/admin/agents/a1/permissions/perm-1", strings.NewReader(body))
		req.SetPathValue("id", "a1")
		req.SetPathValue("request_id", "perm-1")
		rec := httptest.NewRecorder()
		h.handleResolveAgentPermission(rec, req)
		return rec
	}
	for _, body := range []string{
		`null`,
		`{"decision":[{"action_id":"a","outcome":"allow"}]}`,
		`{"decisions":[{"call_id":"a","outcome":"allow"}]}`,
		`{"decisions":[{"action_id":"a","outcome":"deny","Outcome":"allow"}]}`,
	} {
		if rec := submit(body); rec.Code != http.StatusBadRequest || backend.resolved {
			t.Fatalf("invalid decision %s: status=%d resolved=%v", body, rec.Code, backend.resolved)
		}
	}
	rec := submit(`{"decisions":[{"action_id":"a","outcome":"allow"}]}`)
	if rec.Code != http.StatusOK || !backend.resolved {
		t.Fatalf("status=%d resolved=%v body=%s", rec.Code, backend.resolved, rec.Body.String())
	}
	var response struct {
		Status         string `json:"status"`
		RequestID      string `json:"request_id"`
		ResumeRequired bool   `json:"resume_required"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response.Status != "accepted" || response.RequestID != "perm-1" || !response.ResumeRequired {
		t.Fatalf("response=%+v err=%v", response, err)
	}
}

func TestResolveAgentPermissionAuditRetainsClaimedRunCorrelation(t *testing.T) {
	store := newAgentConfigStore()
	a := &agentpkg.Agent{ID: "a1", Name: "A1", Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeBuiltin, Builtin: &agentpkg.BuiltinRuntime{}}}
	if err := store.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	backend := &permissionResponseBackend{}
	registry := agentexecution.NewRegistry()
	if err := registry.Register(backend); err != nil {
		t.Fatal(err)
	}
	broker := agentexecution.NewPermissionBroker()
	t.Cleanup(func() { broker.Close(agentexecution.WithPermissionSource(context.Background(), "test_cleanup")) })
	runID := "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := broker.Register(agentexecution.PendingPermission{
		RequestID: "perm-claimed", AgentID: a.ID, RuntimeType: agentpkg.RuntimeTypeBuiltin,
		RunID: runID, SessionID: "session-1", ExpiresAt: time.Now().Add(time.Minute),
	}, "cont-claimed", claimedAuditContinuation{}); err != nil {
		t.Fatal(err)
	}
	// Simulate a concurrent entrypoint winning the atomic claim before this
	// Admin request begins; the bounded claimed metadata must still correlate
	// the audit span.
	if err := broker.Resolve(t.Context(), a.ID, agentexecution.PermissionDecision{RequestID: "perm-claimed", Outcome: "allow"}); err != nil {
		t.Fatal(err)
	}
	sink := &adminCaptureSink{}
	h := &Handler{
		agentManager: agentpkg.NewManager(store), runtimeRegistry: registry,
		permissionBroker: broker, usageObserver: usage.NewObserver(sink),
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/agents/a1/permissions/perm-claimed", strings.NewReader(`{"outcome":"allow"}`))
	req.SetPathValue("id", a.ID)
	req.SetPathValue("request_id", "perm-claimed")
	rec := httptest.NewRecorder()
	h.handleResolveAgentPermission(rec, req)

	if rec.Code != http.StatusOK || len(sink.events) != 1 {
		t.Fatalf("status/events = %d/%#v; body=%s", rec.Code, sink.events, rec.Body.String())
	}
	ev, ok := sink.events[0].(usage.BuiltinUsageEvent)
	if !ok || ev.AgentID != a.ID || ev.RuntimeType != agentpkg.RuntimeTypeBuiltin || ev.RunID != runID || ev.SessionID != "session-1" || ev.PermissionRequestID != "perm-claimed" || ev.Operation != "permission" || ev.ResultStatus != "success" {
		t.Fatalf("claimed permission audit = %#v", sink.events[0])
	}
}

func TestCancelAgentRunBackendUnavailableIsRetryable(t *testing.T) {
	store := newAgentConfigStore()
	a := &agentpkg.Agent{ID: "a1", Name: "A1", Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeBuiltin, Builtin: &agentpkg.BuiltinRuntime{}}}
	if err := store.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	registry := agentexecution.NewRegistry()
	if err := registry.Register(&retryableCancelBackend{}); err != nil {
		t.Fatal(err)
	}
	sink := &adminCaptureSink{}
	h := &Handler{agentManager: agentpkg.NewManager(store), runtimeRegistry: registry, usageObserver: usage.NewObserver(sink)}
	req := httptest.NewRequest(http.MethodDelete, "/admin/agents/a1/runs/run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil)
	req.SetPathValue("id", "a1")
	req.SetPathValue("run_id", "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	rec := httptest.NewRecorder()
	h.handleCancelAgentRun(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("status=%d retry-after=%q body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if len(sink.events) != 1 {
		t.Fatalf("cancel audit events = %#v", sink.events)
	}
	ev, ok := sink.events[0].(usage.BuiltinUsageEvent)
	if !ok || ev.RouteKind != "agent" || ev.RouteProtocol != "admin" || ev.AgentID != "a1" || ev.RuntimeType != "builtin" || ev.RunID != "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || ev.Operation != "run_cancel" || ev.ResultStatus != "error" {
		t.Fatalf("cancel audit = %#v", sink.events[0])
	}
}

type agentConfigStore struct {
	mu    sync.RWMutex
	items map[string]*agentpkg.Agent
}

func newAgentConfigStore() *agentConfigStore {
	return &agentConfigStore{items: map[string]*agentpkg.Agent{}}
}

func (s *agentConfigStore) unwrap(obj any) (*agentpkg.Agent, error) {
	if u, ok := obj.(configstore.ObjectUnwrapper); ok {
		obj = u.ConfigStoreObject()
	}
	cfg, ok := obj.(*agentpkg.Agent)
	if !ok {
		return nil, fmt.Errorf("unexpected object type %T", obj)
	}
	return cfg, nil
}

func (s *agentConfigStore) Create(_ context.Context, obj any) error {
	cfg, err := s.unwrap(obj)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cloned := *cfg
	s.items[cloned.ID] = &cloned
	return nil
}

func (s *agentConfigStore) Update(_ context.Context, obj any) error {
	cfg, err := s.unwrap(obj)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cloned := *cfg
	s.items[cloned.ID] = &cloned
	return nil
}

func (s *agentConfigStore) Delete(_ context.Context, keyParts ...any) error {
	id := fmt.Sprint(keyParts[0])
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, id)
	return nil
}

func (s *agentConfigStore) Get(_ context.Context, keyParts ...any) (any, error) {
	id := fmt.Sprint(keyParts[0])
	s.mu.RLock()
	defer s.mu.RUnlock()
	cfg, ok := s.items[id]
	if !ok {
		return nil, configstore.ErrNotFound
	}
	cloned := *cfg
	return &cloned, nil
}

func (s *agentConfigStore) List(_ context.Context) ([]any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]any, 0, len(s.items))
	for _, cfg := range s.items {
		cloned := *cfg
		out = append(out, &cloned)
	}
	return out, nil
}

func (s *agentConfigStore) ListByTag(context.Context, string) ([]any, error) {
	return s.List(context.Background())
}

func (s *agentConfigStore) ListByTagPrefix(context.Context, string) ([]any, error) {
	return s.List(context.Background())
}

func (s *agentConfigStore) GetByIndex(context.Context, string, any) (any, error) {
	return nil, configstore.ErrNotFound
}

type recordingUsageQuery struct {
	opts          usage.EventListOptions
	seriesOpts    usage.TimeseriesOptions
	breakdownOpts usage.BreakdownOptions
	seriesErr     error
	builtinOpts   usage.BreakdownOptions
	builtinErr    error
}

func (q *recordingUsageQuery) Summary() (usage.Summary, error) { return usage.Summary{}, nil }
func (q *recordingUsageQuery) ListEvents(string, usage.EventListOptions) (usage.EventListResponse, error) {
	return usage.EventListResponse{}, nil
}
func (q *recordingUsageQuery) ListInteractions(opts usage.EventListOptions) (usage.EventListResponse, error) {
	q.opts = opts
	return usage.EventListResponse{Limit: opts.Limit}, nil
}
func (q *recordingUsageQuery) LLMTimeseries(opts usage.TimeseriesOptions) (usage.SeriesResponse, error) {
	q.seriesOpts = opts
	if q.seriesErr != nil {
		return usage.SeriesResponse{}, q.seriesErr
	}
	return usage.SeriesResponse{Bucket: opts.Bucket, GroupBy: opts.GroupBy}, nil
}
func (q *recordingUsageQuery) LLMBreakdown(usage.BreakdownOptions) (usage.BreakdownResponse, error) {
	return usage.BreakdownResponse{}, nil
}
func (q *recordingUsageQuery) MCPTimeseries(usage.TimeseriesOptions) (usage.SeriesResponse, error) {
	return usage.SeriesResponse{}, nil
}
func (q *recordingUsageQuery) MCPBreakdown(usage.BreakdownOptions) (usage.BreakdownResponse, error) {
	return usage.BreakdownResponse{}, nil
}
func (q *recordingUsageQuery) MCPToolsSummary(usage.SummaryOptions) (usage.BreakdownResponse, error) {
	return usage.BreakdownResponse{}, nil
}
func (q *recordingUsageQuery) ACPTimeseries(usage.TimeseriesOptions) (usage.SeriesResponse, error) {
	return usage.SeriesResponse{}, nil
}
func (q *recordingUsageQuery) ACPBreakdown(usage.BreakdownOptions) (usage.BreakdownResponse, error) {
	return usage.BreakdownResponse{}, nil
}
func (q *recordingUsageQuery) BuiltinSummary(opts usage.BreakdownOptions) (usage.BreakdownResponse, error) {
	q.builtinOpts = opts
	return usage.BreakdownResponse{GroupBy: opts.GroupBy, Items: []map[string]any{{"group_value": "turn", "request_count": int64(2)}}}, q.builtinErr
}
func (q *recordingUsageQuery) InteractionsTimeseries(opts usage.TimeseriesOptions) (usage.SeriesResponse, error) {
	q.seriesOpts = opts
	return usage.SeriesResponse{Bucket: opts.Bucket, GroupBy: opts.GroupBy}, nil
}
func (q *recordingUsageQuery) InteractionsSummary(opts usage.BreakdownOptions) (usage.BreakdownResponse, error) {
	q.breakdownOpts = opts
	return usage.BreakdownResponse{GroupBy: opts.GroupBy, Limit: opts.Limit}, nil
}

func TestAgentInteractionsAllowsDiagnosticFilters(t *testing.T) {
	store := newAgentConfigStore()
	manager := agentpkg.NewManager(store)
	if err := manager.Create(t.Context(), agentpkg.Agent{
		ID:   "coding-agent",
		Name: "Coding Agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{
			Launcher: "codex", CWD: "/tmp", AllowedRoots: []string{"/tmp"},
		}},
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	query := &recordingUsageQuery{}
	h := &Handler{agentManager: manager, usageQuery: query}
	req := httptest.NewRequest(http.MethodGet, "/admin/agents/coding-agent/interactions?trace_id=t1&parent_span_id=p1&service_id=mcp-connector&session_id=sess-1&agent_depth=2&permission_request_id=permission-1", nil)
	req.SetPathValue("id", "coding-agent")
	rec := httptest.NewRecorder()

	h.handleGetAgentInteractions(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	for key, want := range map[string]string{
		"trace_id":              "t1",
		"parent_span_id":        "p1",
		"service_id":            "mcp-connector",
		"session_id":            "sess-1",
		"agent_depth":           "2",
		"permission_request_id": "permission-1",
	} {
		if got := query.opts.Filters[key]; got != want {
			t.Fatalf("filter %s = %q, want %q; filters=%#v", key, got, want, query.opts.Filters)
		}
	}
}

func TestMetricInteractionsAllowsServiceAndSessionFilters(t *testing.T) {
	query := &recordingUsageQuery{}
	h := &Handler{usageQuery: query}
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions?service_id=codex-main&session_id=sess-1", nil)
	rec := httptest.NewRecorder()

	h.handleListMetricInteractions(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if query.opts.Filters["service_id"] != "codex-main" || query.opts.Filters["session_id"] != "sess-1" {
		t.Fatalf("interaction filters = %#v, want service_id and session_id preserved", query.opts.Filters)
	}
}

func TestMetricInteractionsResolvesAgentAttribution(t *testing.T) {
	store := newAgentConfigStore()
	manager := agentpkg.NewManager(store)
	if err := manager.Create(t.Context(), agentpkg.Agent{
		ID:   "coding-agent",
		Name: "Coding Agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{
			Launcher: "codex", CWD: "/tmp", AllowedRoots: []string{"/tmp"},
		}},
		Routes: agentpkg.Routes{LLMRouteIDs: []string{"llm-route"}},
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	query := &recordingUsageQuery{}
	h := &Handler{agentManager: manager, usageQuery: query}
	// agent_id on the generic interactions endpoint must resolve to full attribution
	// (durable tag only for shared LLM routes), not a literal agent_id filter — unified with
	// the per-agent interactions read and the metrics endpoints.
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions?agent_id=coding-agent&route_kind=llm", nil)
	rec := httptest.NewRecorder()

	h.handleListMetricInteractions(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	attr := query.opts.Attribution
	if attr == nil || attr.AgentID != "coding-agent" {
		t.Fatalf("attribution = %+v, want AgentID=coding-agent", attr)
	}
	if len(attr.RouteIDs) != 0 {
		t.Fatalf("shared LLM routes must not establish attribution: %#v", attr.RouteIDs)
	}
	// agent_id must not leak into the literal filter map; other filters still apply.
	if _, ok := query.opts.Filters["agent_id"]; ok {
		t.Fatalf("agent_id leaked into filters: %#v", query.opts.Filters)
	}
	if query.opts.Filters["route_kind"] != "llm" {
		t.Fatalf("route_kind filter = %q, want llm", query.opts.Filters["route_kind"])
	}
}

func TestMetricInteractionsUnknownAgentReturns404(t *testing.T) {
	store := newAgentConfigStore()
	manager := agentpkg.NewManager(store)
	h := &Handler{agentManager: manager, usageQuery: &recordingUsageQuery{}}
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions?agent_id=ghost", nil)
	rec := httptest.NewRecorder()

	h.handleListMetricInteractions(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

func TestMetricInteractionsSummaryAllowsServiceAndSessionFilters(t *testing.T) {
	query := &recordingUsageQuery{}
	h := &Handler{usageQuery: query}
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions/summary?group_by=route_kind&service_id=codex-main&session_id=sess-1", nil)
	rec := httptest.NewRecorder()

	h.handleMetricInteractionsSummary(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if query.breakdownOpts.Filters["service_id"] != "codex-main" || query.breakdownOpts.Filters["session_id"] != "sess-1" {
		t.Fatalf("summary filters = %#v, want service_id and session_id preserved", query.breakdownOpts.Filters)
	}
}

func TestMetricInteractionsTimeseriesPreservesUnifiedFilters(t *testing.T) {
	query := &recordingUsageQuery{}
	h := &Handler{usageQuery: query}
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions/timeseries?bucket=3h&group_by=route_id&route_kind=agent&runtime_type=builtin", nil)
	rec := httptest.NewRecorder()

	h.handleMetricInteractionsTimeseries(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if query.seriesOpts.Bucket != "3h" || query.seriesOpts.GroupBy != "route_id" {
		t.Fatalf("timeseries options = %#v", query.seriesOpts)
	}
	if query.seriesOpts.Filters["route_kind"] != "agent" || query.seriesOpts.Filters["runtime_type"] != "builtin" {
		t.Fatalf("timeseries filters = %#v, want agent and builtin", query.seriesOpts.Filters)
	}
}

func TestMetricInteractionsTimeseriesWithoutQueryValidatesBucket(t *testing.T) {
	t.Run("canonical alias", func(t *testing.T) {
		h := &Handler{}
		req := httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions/timeseries?bucket=hours", nil)
		rec := httptest.NewRecorder()

		h.handleMetricInteractionsTimeseries(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var resp usage.SeriesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Bucket != "hour" {
			t.Fatalf("bucket = %q, want canonical hour", resp.Bucket)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		h := &Handler{}
		req := httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions/timeseries?bucket=week", nil)
		rec := httptest.NewRecorder()

		h.handleMetricInteractionsTimeseries(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestSuccessFromAnyHandlesNormalizedBoolRows(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  bool
	}{
		{true, true},
		{false, false},
		{int64(1), true},
		{int64(0), false},
	} {
		if got := successFromAny(tc.value); got != tc.want {
			b, _ := json.Marshal(tc.value)
			t.Fatalf("successFromAny(%s) = %v, want %v", string(b), got, tc.want)
		}
	}
}

func TestAgentUsageIncludesAttributedLLMTimeseries(t *testing.T) {
	store := newAgentConfigStore()
	manager := agentpkg.NewManager(store)
	if err := manager.Create(t.Context(), agentpkg.Agent{
		ID:   "coding-agent",
		Name: "Coding Agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{
			Launcher: "codex", CWD: "/tmp", AllowedRoots: []string{"/tmp"},
		}},
		Routes: agentpkg.Routes{LLMRouteIDs: []string{"llm-route"}},
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	query := &recordingUsageQuery{}
	h := &Handler{agentManager: manager, usageQuery: query}
	req := httptest.NewRequest(http.MethodGet, "/admin/agents/coding-agent/usage?bucket=day&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z", nil)
	req.SetPathValue("id", "coding-agent")
	rec := httptest.NewRecorder()

	h.handleGetAgentUsage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if query.seriesOpts.Bucket != "day" || query.seriesOpts.GroupBy != "route_id" {
		t.Fatalf("series opts = %+v, want bucket=day group_by=route_id", query.seriesOpts)
	}
	if query.seriesOpts.Attribution == nil || query.seriesOpts.Attribution.AgentID != "coding-agent" {
		t.Fatalf("series attribution = %+v, want coding-agent", query.seriesOpts.Attribution)
	}
	if len(query.seriesOpts.Attribution.RouteIDs) != 0 {
		t.Fatalf("shared LLM routes must not establish attribution: %#v", query.seriesOpts.Attribution.RouteIDs)
	}
	if query.builtinOpts.From != "2026-01-01T00:00:00Z" || query.builtinOpts.To != "2026-01-02T00:00:00Z" || query.builtinOpts.GroupBy != "operation" || query.builtinOpts.Attribution == nil || query.builtinOpts.Attribution.AgentID != "coding-agent" {
		t.Fatalf("builtin opts = %+v", query.builtinOpts)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var builtin usage.BreakdownResponse
	if err := json.Unmarshal(body["builtin"], &builtin); err != nil {
		t.Fatal(err)
	}
	if len(builtin.Items) != 1 || builtin.Items[0]["request_count"] != float64(2) {
		t.Fatalf("builtin response = %+v", builtin)
	}
	query.builtinErr = errors.New("builtin query failed")
	rec = httptest.NewRecorder()
	h.handleGetAgentUsage(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("builtin failure status = %d", rec.Code)
	}

}

func TestMetricsTimeseriesResolvesAgentAttribution(t *testing.T) {
	store := newAgentConfigStore()
	manager := agentpkg.NewManager(store)
	if err := manager.Create(t.Context(), agentpkg.Agent{
		ID:   "coding-agent",
		Name: "Coding Agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{
			Launcher: "codex", CWD: "/tmp", AllowedRoots: []string{"/tmp"},
		}},
		Routes: agentpkg.Routes{LLMRouteIDs: []string{"llm-route"}},
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	query := &recordingUsageQuery{}
	h := &Handler{agentManager: manager, usageQuery: query}
	// The generic metrics endpoints must resolve agent_id into the FULL attribution
	// (durable tag only for shared LLM routes), not a literal agent_id filter — this
	// is what makes an agent-filtered read a superset of the per-agent usage rollup.
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics/llm/timeseries?agent_id=coding-agent", nil)
	rec := httptest.NewRecorder()

	h.handleLLMMetricsTimeseries(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	attr := query.seriesOpts.Attribution
	if attr == nil || attr.AgentID != "coding-agent" {
		t.Fatalf("attribution = %+v, want AgentID=coding-agent", attr)
	}
	if len(attr.RouteIDs) != 0 {
		t.Fatalf("shared LLM routes must not establish attribution: %#v", attr.RouteIDs)
	}
	// agent_id must NOT leak into the literal filter map (attribution handles it).
	if _, ok := query.seriesOpts.Filters["agent_id"]; ok {
		t.Fatalf("agent_id leaked into filters: %#v", query.seriesOpts.Filters)
	}

	interactionReq := httptest.NewRequest(http.MethodGet, "/admin/metrics/interactions/timeseries?agent_id=coding-agent", nil)
	interactionRec := httptest.NewRecorder()
	h.handleMetricInteractionsTimeseries(interactionRec, interactionReq)
	if interactionRec.Code != http.StatusOK {
		t.Fatalf("interaction status = %d, body = %s", interactionRec.Code, interactionRec.Body.String())
	}
	interactionAttr := query.seriesOpts.Attribution
	if interactionAttr == nil || interactionAttr.AgentID != "coding-agent" {
		t.Fatalf("interaction attribution = %+v, want AgentID=coding-agent", interactionAttr)
	}
	if len(interactionAttr.RouteIDs) != 0 {
		t.Fatalf("shared LLM routes must not establish attribution: %#v", interactionAttr.RouteIDs)
	}
	if _, ok := query.seriesOpts.Filters["agent_id"]; ok {
		t.Fatalf("agent_id leaked into interaction filters: %#v", query.seriesOpts.Filters)
	}
}

func TestMetricsBreakdownUnknownAgentReturns404(t *testing.T) {
	store := newAgentConfigStore()
	manager := agentpkg.NewManager(store)
	h := &Handler{agentManager: manager, usageQuery: &recordingUsageQuery{}}
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics/llm/breakdown?agent_id=ghost", nil)
	rec := httptest.NewRecorder()

	h.handleLLMMetricsBreakdown(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

func TestMetricsTimeseriesWithoutAgentHasNoAttribution(t *testing.T) {
	query := &recordingUsageQuery{}
	// No agentManager: a request without agent_id must never touch it.
	h := &Handler{usageQuery: query}
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics/llm/timeseries?group_by=route_id", nil)
	rec := httptest.NewRecorder()

	h.handleLLMMetricsTimeseries(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if query.seriesOpts.GroupBy != "route_id" {
		t.Fatalf("series opts = %+v, want group_by=route_id (handler ran)", query.seriesOpts)
	}
	if query.seriesOpts.Attribution != nil {
		t.Fatalf("attribution = %+v, want nil when no agent_id", query.seriesOpts.Attribution)
	}
}

func TestAgentUsageReturnsBadRequestOnMetricQueryError(t *testing.T) {
	store := newAgentConfigStore()
	manager := agentpkg.NewManager(store)
	if err := manager.Create(t.Context(), agentpkg.Agent{
		ID:   "coding-agent",
		Name: "Coding Agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{
			Launcher: "codex", CWD: "/tmp", AllowedRoots: []string{"/tmp"},
		}},
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	h := &Handler{agentManager: manager, usageQuery: &recordingUsageQuery{seriesErr: errors.New("bucket must be hour or day")}}
	req := httptest.NewRequest(http.MethodGet, "/admin/agents/coding-agent/usage?bucket=bad", nil)
	req.SetPathValue("id", "coding-agent")
	rec := httptest.NewRecorder()

	h.handleGetAgentUsage(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s; want 400", rec.Code, rec.Body.String())
	}
}

type sessionDiscoveryBackend struct{}

func (sessionDiscoveryBackend) RuntimeType() string { return agentpkg.RuntimeTypeACP }
func (sessionDiscoveryBackend) Capabilities(context.Context, agentpkg.Agent) (agentexecution.Capabilities, error) {
	return agentexecution.Capabilities{
		Executable: true, Sessions: agentexecution.SessionCapabilities{DiscoveryPending: true},
	}, nil
}
func (sessionDiscoveryBackend) ServeTurn(context.Context, agentpkg.Agent, agentexecution.TurnRequest, agentexecution.EventSink) error {
	return nil
}
func (sessionDiscoveryBackend) ListSessions(context.Context, agentpkg.Agent, agentexecution.ListSessionsRequest) (agentexecution.ListSessionsResponse, error) {
	return agentexecution.ListSessionsResponse{Sessions: []agentexecution.Session{{SessionID: "discovered"}}}, nil
}
func (sessionDiscoveryBackend) LoadTranscript(_ context.Context, _ agentpkg.Agent, req agentexecution.TranscriptRequest) (agentexecution.TranscriptResponse, error) {
	return agentexecution.TranscriptResponse{SessionID: req.SessionID}, nil
}

func TestAdminSessionReadsCanDiscoverCapabilities(t *testing.T) {
	store := newAgentConfigStore()
	a := &agentpkg.Agent{ID: "worker", Name: "Worker", Runtime: agentpkg.Runtime{
		Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{Launcher: "codex", CWD: t.TempDir()},
	}}
	if err := store.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	registry := agentexecution.NewRegistry()
	if err := registry.Register(sessionDiscoveryBackend{}); err != nil {
		t.Fatal(err)
	}
	h := &Handler{agentManager: agentpkg.NewManager(store), runtimeRegistry: registry}
	req := httptest.NewRequest(http.MethodGet, "/admin/agents/worker/sessions", nil)
	req.SetPathValue("id", a.ID)
	req.SetPathValue("session_id", "discovered")

	for _, handle := range []http.HandlerFunc{h.handleListAgentSessions, h.handleGetAgentTranscript} {
		rec := httptest.NewRecorder()
		handle.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "discovered") {
			t.Fatalf("first session read status=%d body=%s", rec.Code, rec.Body)
		}
	}
}

func TestAgentWriteRejectsRepeatedBuiltinEnvelope(t *testing.T) {
	h := &Handler{agentManager: agentpkg.NewManager(newAgentConfigStore())}
	const raw = `{"id":"worker","name":"Worker","routes":{"llm_route_ids":["r"]},"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},"permissions":{"mode":"interactive"}},"Builtin":{"model":{"llm_route_id":"r"}}}}`
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/admin/agents", strings.NewReader(raw))
		if method == http.MethodPost {
			h.handleCreateAgent(rec, req)
		} else {
			req.SetPathValue("id", "worker")
			h.handleUpdateAgent(rec, req)
		}
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "duplicate") {
			t.Errorf("%s: got %d %s", method, rec.Code, rec.Body.String())
		}
	}
}

func TestAgentResourceUpdateRejectsAmbiguousReplacements(t *testing.T) {
	manager := agentpkg.NewManager(newAgentConfigStore())
	a := agentpkg.Agent{
		ID: "worker", Name: "Worker",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{
			CardURL: "https://example.com/card", Protocol: "a2a",
		}},
		Routes:    agentpkg.Routes{LLMRouteIDs: []string{"chat"}},
		Resources: agentpkg.Resources{ConnectorIDs: []string{"tools"}},
	}
	if err := manager.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	h := &Handler{agentManager: manager}
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/admin/agents/worker/resources", strings.NewReader(body))
		req.SetPathValue("id", a.ID)
		rec := httptest.NewRecorder()
		h.handleUpdateAgentResources(rec, req)
		return rec
	}
	generation := manager.SnapshotGeneration()
	for _, body := range []string{
		`{"routes":{"llm_route_ids":["chat"]},"Routes":{}}`,
		`{"resources":{"connector_ids":["tools"]},"RESOURCES":null}`,
		`{"routes":{"llm_route_ids":["chat"],"LLM_Route_IDs":[]}}`,
		`{"resouces":{"connector_ids":["tools"]}}`,
		`null`,
	} {
		if rec := put(body); rec.Code != http.StatusBadRequest {
			t.Errorf("PUT %s: got %d %s", body, rec.Code, rec.Body.String())
		}
	}
	got, err := manager.Get(t.Context(), a.ID)
	if err != nil || manager.SnapshotGeneration() != generation ||
		len(got.Routes.LLMRouteIDs) != 1 || len(got.Resources.ConnectorIDs) != 1 {
		t.Fatalf("invalid request changed Agent: %+v, err=%v", got, err)
	}
	if rec := put(`{"Routes":{},"Resources":{}}`); rec.Code != http.StatusOK {
		t.Fatalf("explicit clear: %d %s", rec.Code, rec.Body.String())
	}
	if got, ok := manager.GetSnapshot(a.ID); !ok || len(got.Routes.LLMRouteIDs) != 0 || len(got.Resources.ConnectorIDs) != 0 {
		t.Fatalf("explicit clear failed: %+v", got)
	}
}
