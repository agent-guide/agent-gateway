package dispatcher

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"go.uber.org/zap"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	acplauncher "github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/agent/execution/executiontest"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	configschema "github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	configstoresqlite "github.com/agent-guide/agent-gateway/pkg/configstore/sqlite"
	"github.com/agent-guide/agent-gateway/pkg/gateway"
	"github.com/agent-guide/agent-gateway/pkg/gateway/agentroute"
	llmroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	"github.com/agent-guide/agent-gateway/pkg/gateway/routecore"
	virtualkeypkg "github.com/agent-guide/agent-gateway/pkg/gateway/virtualkey"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

type builtinFakeProvider struct{}

func (builtinFakeProvider) Chat(_ context.Context, _ *provider.ChatRequest) (*provider.ChatResponse, error) {
	msg := schema.AssistantMessage("builtin says hi", nil)
	msg.ResponseMeta = &schema.ResponseMeta{
		FinishReason: "stop",
		Usage:        &schema.TokenUsage{PromptTokens: 5, CompletionTokens: 4, TotalTokens: 9},
	}
	return &provider.ChatResponse{Message: msg}, nil
}

func (p builtinFakeProvider) StreamChat(ctx context.Context, req *provider.ChatRequest) (*schema.StreamReader[*schema.Message], error) {
	resp, err := p.Chat(ctx, req)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(resp.Message, nil)
	sw.Close()
	return sr, nil
}

func (builtinFakeProvider) ListModels(context.Context) ([]provider.ModelInfo, error) { return nil, nil }
func (builtinFakeProvider) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{}
}
func (builtinFakeProvider) Config() provider.ProviderConfig {
	return provider.ProviderConfig{Id: "fake", ProviderType: "fake"}
}

type builtinCaptureSink struct{ events []any }

func (s *builtinCaptureSink) Enqueue(v any) bool {
	s.events = append(s.events, v)
	return true
}

func eventsOfType[T any](events []any) []T {
	var out []T
	for _, ev := range events {
		if typed, ok := ev.(T); ok {
			out = append(out, typed)
		}
	}
	return out
}

type agentHandlerCapabilityBackend struct {
	*executiontest.Backend
	permissionCalls []agentexecution.PermissionDecision
	transcriptCalls []agentexecution.TranscriptRequest
}

func (b *agentHandlerCapabilityBackend) ResolvePermission(_ context.Context, _ agentpkg.Agent, decision agentexecution.PermissionDecision) error {
	b.permissionCalls = append(b.permissionCalls, decision)
	return nil
}

func (*agentHandlerCapabilityBackend) ListSessions(context.Context, agentpkg.Agent, agentexecution.ListSessionsRequest) (agentexecution.ListSessionsResponse, error) {
	return agentexecution.ListSessionsResponse{Sessions: []agentexecution.Session{{SessionID: "discovered"}}}, nil
}

func (b *agentHandlerCapabilityBackend) LoadTranscript(_ context.Context, _ agentpkg.Agent, req agentexecution.TranscriptRequest) (agentexecution.TranscriptResponse, error) {
	b.transcriptCalls = append(b.transcriptCalls, req)
	return agentexecution.TranscriptResponse{
		SessionID: req.SessionID,
		Messages:  []agentexecution.TranscriptMessage{{Role: "assistant", Text: "saved reply"}},
	}, nil
}

func createAgentRoute(t *testing.T, gw *gateway.AgentGateway, agentID, pathPrefix string, requireVirtualKey bool) string {
	t.Helper()
	cfg := agentroute.AgentRouteConfig{
		RouteMetadata: agentroute.RouteMetadata{
			MatchPolicy: agentroute.RouteMatch{PathPrefix: pathPrefix},
			AuthPolicy:  agentroute.RouteAuthPolicy{RequireVirtualKey: requireVirtualKey},
		},
		AgentID: agentID,
	}
	cfg.Normalize()
	stored, err := cfg.ToConfig()
	if err != nil {
		t.Fatalf("agent route ToConfig: %v", err)
	}
	if err := gw.AgentRouteResolver().CreateConfig(t.Context(), stored, "test"); err != nil {
		t.Fatalf("create agent route: %v", err)
	}
	return cfg.ID
}

func TestDispatchHTTPAgentPathBTurn(t *testing.T) {
	ctx := t.Context()
	store, err := configstore.OpenBackend(ctx, "sqlite", configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := configschema.RegisterDefaultStores(store); err != nil {
		t.Fatal(err)
	}
	var sawVersion, sawTrace, sawDepth bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/card" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, "{\"name\":\"Remote\",\"description\":\"\",\"version\":\"1\",\"capabilities\":{\"streaming\":false},"+
				"\"defaultInputModes\":[\"text/plain\"],\"defaultOutputModes\":[\"text/plain\"],\"skills\":[],"+
				"\"supportedInterfaces\":[{\"url\":%q,\"protocolBinding\":\"JSONRPC\",\"protocolVersion\":\"1.0\"}]}", server.URL+"/a2a")
			return
		}
		sawVersion = r.Header.Get("A2A-Version") == "1.0"
		sawTrace = strings.HasPrefix(r.Header.Get("traceparent"), "00-")
		sawDepth = r.Header.Get("X-Agent-Depth") == "1"
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		id, _ := request["id"].(string)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "{\"jsonrpc\":\"2.0\",\"id\":%q,\"result\":{\"task\":{\"id\":\"task-1\",\"contextId\":\"ctx-1\",\"status\":{\"state\":\"TASK_STATE_COMPLETED\",\"message\":{\"messageId\":\"m1\",\"role\":\"ROLE_AGENT\",\"parts\":[{\"text\":\"remote answer\"}]}}}}}", id)
	}))
	defer server.Close()
	sink := &usage.InMemorySink{}
	gw := gateway.NewAgentGateway()
	if err := gw.Bootstrap(ctx, gateway.BootstrapOptions{
		ConfigStoreBackend: store,
		UsageObserver:      usage.NewObserver(sink),
	}); err != nil {
		t.Fatal(err)
	}
	if err := gw.AgentManager().Create(ctx, agentpkg.Agent{
		ID: "http-agent", Name: "HTTP Agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{
			CardURL: server.URL + "/card", Protocol: "a2a",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	createAgentRoute(t, gw, "http-agent", "/agents/http", false)
	handler := NewHandler(gw, nil, zap.NewNop(), HandlerOptions{EnableAgent: true})
	req := httptest.NewRequest(http.MethodPost, "/agents/http/turn", strings.NewReader("{\"input\":\"hello\"}"))
	rec := httptest.NewRecorder()
	if err := handler.Dispatch(rec, req, nil); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "remote answer") || !strings.Contains(rec.Body.String(), "event: done") {
		t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
	}
	if !sawVersion || !sawTrace || !sawDepth {
		t.Fatalf("southbound headers version=%v trace=%v depth=%v", sawVersion, sawTrace, sawDepth)
	}
}

// TestDispatchAgentRouteEndToEnd covers the M4 AgentRouteConfig acceptance surface:
// one kind=agent route executes a builtin Agent through the common envelope,
// keeps its route id/URL/VirtualKey when the Agent's runtime type changes,
// fails closed for disabled and non-executable targets without invoking a
// backend, and rejects unknown wire fields with unsupported_option.
func TestDispatchAgentRouteEndToEnd(t *testing.T) {
	ctx := t.Context()
	backend, err := configstore.OpenBackend(ctx, "sqlite", configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatalf("open sqlite backend: %v", err)
	}
	if err := configschema.RegisterDefaultStores(backend); err != nil {
		t.Fatalf("register default stores: %v", err)
	}

	llmRoute := llmroutepkg.LLMRoute{
		RouteMetadata: llmroutepkg.RouteMetadata{
			ID:          "chat-main",
			Kind:        routecore.RouteKindLLM,
			Protocol:    llmroutepkg.RouteProtocolOpenAI,
			MatchPolicy: llmroutepkg.RouteMatchPolicy{PathPrefix: "/v1"},
		},
		TargetPolicy: &llmroutepkg.RouteModelPolicy{
			DefaultModel: "gpt-4.1", ModelTargets: []llmroutepkg.RouteModelTarget{{Name: "gpt-4.1", Kind: "provider-model", ProviderID: "fake", UpstreamModel: "gpt-4.1"}},
		},
	}
	llmRouteCfg, err := llmRoute.ToConfig()
	if err != nil {
		t.Fatalf("llm route ToConfig: %v", err)
	}

	store, err := backend.Get(configschema.StoreACPLaunchers)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, acplauncher.Definition{
		ID:       "unavailable",
		Launcher: acplauncher.Launcher{Command: filepath.Join(t.TempDir(), "missing-agent")},
	}); err != nil {
		t.Fatal(err)
	}

	sink := &builtinCaptureSink{}
	gw := gateway.NewAgentGateway()
	if err := gw.Bootstrap(ctx, gateway.BootstrapOptions{StaticProviderModels: fixtureProviderModels([]routecore.RouteConfig{llmRouteCfg}, backend),
		StaticLLMRoutes:    []routecore.RouteConfig{llmRouteCfg},
		StaticProviders:    map[string]provider.Provider{"fake": builtinFakeProvider{}},
		ConfigStoreBackend: backend,
		UsageObserver:      usage.NewObserver(sink),
	}); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	if err := gw.AgentManager().Create(ctx, agentpkg.Agent{
		ID:   "unified",
		Name: "Unified",
		Runtime: agentpkg.Runtime{
			Type: agentpkg.RuntimeTypeBuiltin,
			Builtin: &agentpkg.BuiltinRuntime{
				Model:    agentpkg.BuiltinModel{LLMRouteID: "chat-main"},
				Topology: agentpkg.BuiltinTopology{Kind: agentpkg.TopologyKindSingle},
			},
		},
		Routes: agentpkg.Routes{LLMRouteIDs: []string{"chat-main"}},
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	// AgentRouteConfig target validation: an unknown agent is rejected, the existing
	// one is accepted.
	ghostCfg := agentroute.AgentRouteConfig{
		RouteMetadata: agentroute.RouteMetadata{MatchPolicy: agentroute.RouteMatch{PathPrefix: "/agents/ghost"}},
		AgentID:       "ghost",
	}
	ghostCfg.Normalize()
	storedGhost, _ := ghostCfg.ToConfig()
	if err := gw.AgentRouteResolver().CreateConfig(ctx, storedGhost, "test"); err == nil {
		t.Fatal("AgentRouteConfig create accepted an unknown target agent")
	}
	routeID := createAgentRoute(t, gw, "unified", "/agents/unified", true)
	if routeID != "agent:unified:agents-unified" {
		t.Fatalf("route id = %q", routeID)
	}

	virtualKey := virtualkeypkg.VirtualKey{ID: "vk-1", Key: "vk-secret", AllowedRouteIDs: []string{routeID}}
	if err := gw.VirtualKeyManager().Create(ctx, virtualKey); err != nil {
		t.Fatalf("create virtual key: %v", err)
	}

	handler := NewHandler(gw, nil, zap.NewNop(), HandlerOptions{EnableAgent: true})
	turn := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/agents/unified/turn", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+virtualKey.Key)
		rec := httptest.NewRecorder()
		if err := handler.Dispatch(rec, req, nil); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		return rec
	}

	// Missing virtual key fails before any agent resolution.
	noKey := httptest.NewRequest(http.MethodPost, "/agents/unified/turn", strings.NewReader(`{"input":"hello"}`))
	recNoKey := httptest.NewRecorder()
	if err := handler.Dispatch(recNoKey, noKey, nil); err != nil {
		t.Fatalf("Dispatch without key: %v", err)
	}
	if recNoKey.Code != http.StatusUnauthorized {
		t.Fatalf("missing key status = %d, want 401", recNoKey.Code)
	}

	for _, rejected := range []virtualkeypkg.VirtualKey{
		{Disabled: true, RouteGrantRequired: true},
		{ExpiresAt: time.Unix(1, 0).UTC(), AllowedRouteIDs: []string{routeID}},
		{AllowedRouteIDs: []string{"chat-main"}},
	} {
		if err := gw.VirtualKeyManager().Update(ctx, virtualKey.ID, rejected); err != nil {
			t.Fatal(err)
		}
		rec := turn(`{"input":"hello"}`)
		events := eventsOfType[usage.BuiltinUsageEvent](sink.events)
		if rec.Code != http.StatusUnauthorized || len(events) == 0 || events[len(events)-1].StatusCode != rec.Code {
			t.Fatalf("rejected key status = %d, want 401 on the wire and in usage", rec.Code)
		}
	}
	if err := gw.VirtualKeyManager().Update(ctx, virtualKey.ID, virtualKey); err != nil {
		t.Fatal(err)
	}

	const unmatchedPath = "/agents/unified/extra"
	unmatched := httptest.NewRequest(http.MethodGet, unmatchedPath, nil)
	unmatched.Header.Set("Authorization", "Bearer vk-secret")
	next := &nextHandler{}
	recUnmatched := httptest.NewRecorder()
	eventCount := len(sink.events)
	if err := handler.Dispatch(recUnmatched, unmatched, next); err != nil {
		t.Fatalf("Dispatch unmatched AT endpoint: %v", err)
	}
	if !next.called || next.path != unmatchedPath || recUnmatched.Code != http.StatusTeapot {
		t.Fatalf("AT passthrough called/path/status = %t/%q/%d", next.called, next.path, recUnmatched.Code)
	}
	if len(sink.events) != eventCount {
		t.Fatal("AT passthrough emitted a usage event")
	}

	// Builtin execution over the common envelope.
	rec := turn(`{"input":"hello"}`)
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q body = %q, want SSE", ct, rec.Body.String())
	}
	body := rec.Body.String()
	for _, marker := range []string{"event: content", "builtin says hi", "event: done"} {
		if !strings.Contains(body, marker) {
			t.Fatalf("SSE body missing %q:\n%s", marker, body)
		}
	}
	// The AgentRouteConfig wire is the common envelope: agent_id, run_id, sequence.
	var envelope struct {
		AgentID  string `json:"agent_id"`
		RunID    string `json:"run_id"`
		Sequence uint64 `json:"sequence"`
	}
	firstData := strings.SplitN(strings.SplitN(body, "data: ", 2)[1], "\n", 2)[0]
	if err := json.Unmarshal([]byte(firstData), &envelope); err != nil {
		t.Fatalf("decode envelope %q: %v", firstData, err)
	}
	if envelope.AgentID != "unified" || !agentexecution.ValidRunID(envelope.RunID) || envelope.Sequence != 1 {
		t.Fatalf("common envelope = %+v", envelope)
	}
	// M6 keeps route_kind/protocol unified while selecting the typed builtin
	// event store from runtime_type.
	turnEvents := eventsOfType[usage.BuiltinUsageEvent](sink.events)
	if len(turnEvents) == 0 {
		t.Fatalf("no interaction events recorded: %#v", sink.events)
	}
	turnEvent := turnEvents[len(turnEvents)-1]
	if turnEvent.AgentID != "unified" || turnEvent.RunID != envelope.RunID || turnEvent.RouteKind != "agent" || turnEvent.RuntimeType != "builtin" {
		t.Fatalf("interaction event = %+v", turnEvent)
	}
	if !turnEvent.Success || turnEvent.ResultStatus != "success" {
		t.Fatalf("successful turn status = %+v", turnEvent)
	}
	// The inner LLM call is parented under the agent turn with attribution.
	llmEvents := eventsOfType[usage.LLMUsageEvent](sink.events)
	if len(llmEvents) == 0 || llmEvents[0].AgentID != "unified" || llmEvents[0].RunID != envelope.RunID {
		t.Fatalf("inner llm events = %+v", llmEvents)
	}

	// Unknown top-level fields and foreign runtime options fail closed.
	if rec := turn(`{"input":"hello","thread_id":"t1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown top-level field status = %d, want 400", rec.Code)
	}
	failedTurnEvents := eventsOfType[usage.BuiltinUsageEvent](sink.events)
	failedTurn := failedTurnEvents[len(failedTurnEvents)-1]
	if failedTurn.Success || failedTurn.ResultStatus != "error" || failedTurn.ErrorType != string(agentexecution.ErrorUnsupportedOption) {
		t.Fatalf("pre-stream decode event = %+v, want typed error status", failedTurn)
	}
	if rec := turn(`{"input":"hello","options":{"version":"v1","runtime":{"cwd":"/tmp"}}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("foreign runtime option status = %d, want 400", rec.Code)
	}
	if rec := turn(`{"input":"hello","options":{"version":"v2"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown options version status = %d, want 400", rec.Code)
	}

	// Optional operations fail closed on a backend without the capability.
	sessions := httptest.NewRequest(http.MethodGet, "/agents/unified/sessions", nil)
	sessions.Header.Set("Authorization", "Bearer vk-secret")
	recSessions := httptest.NewRecorder()
	if err := handler.Dispatch(recSessions, sessions, nil); err != nil {
		t.Fatalf("Dispatch sessions: %v", err)
	}
	if recSessions.Code != http.StatusNotImplemented {
		t.Fatalf("builtin sessions status = %d, want 501", recSessions.Code)
	}
	permission := httptest.NewRequest(http.MethodPost, "/agents/unified/permission", strings.NewReader(`{"request_id":"perm-1"}`))
	permission.Header.Set("Authorization", "Bearer vk-secret")
	recPermission := httptest.NewRecorder()
	if err := handler.Dispatch(recPermission, permission, nil); err != nil {
		t.Fatalf("Dispatch permission: %v", err)
	}
	if recPermission.Code != http.StatusNotImplemented {
		t.Fatalf("builtin route permission status = %d, want 501 (new_stream continues on /turn)", recPermission.Code)
	}
	capabilityEvents := eventsOfType[usage.BuiltinUsageEvent](sink.events)
	capabilityEvent := capabilityEvents[len(capabilityEvents)-1]
	if capabilityEvent.Success || capabilityEvent.ResultStatus != "error" || capabilityEvent.ErrorType != string(agentexecution.ErrorCapabilityNotSupported) {
		t.Fatalf("capability rejection event = %+v, want typed error status", capabilityEvent)
	}

	wrongMethod := httptest.NewRequest(http.MethodGet, "/agents/unified/turn", nil)
	wrongMethod.Header.Set("Authorization", "Bearer vk-secret")
	recWrongMethod := httptest.NewRecorder()
	if err := handler.Dispatch(recWrongMethod, wrongMethod, nil); err != nil {
		t.Fatalf("Dispatch wrong method: %v", err)
	}
	methodEvents := eventsOfType[usage.BuiltinUsageEvent](sink.events)
	methodEvent := methodEvents[len(methodEvents)-1]
	if recWrongMethod.Code != http.StatusMethodNotAllowed || methodEvent.Success || methodEvent.ResultStatus != "error" || methodEvent.ErrorType != "method_not_allowed" {
		t.Fatalf("method rejection status/event = %d/%+v", recWrongMethod.Code, methodEvent)
	}

	const followup = `{"input":"hello","session_id":"original"}`
	if rec := turn(followup); rec.Code != http.StatusOK {
		t.Fatalf("start session: %d", rec.Code)
	}
	virtualKey.Description = "edited"
	if err := gw.VirtualKeyManager().Update(ctx, virtualKey.ID, virtualKey); err != nil {
		t.Fatal(err)
	}
	if rec := turn(followup); rec.Code != http.StatusOK {
		t.Fatalf("unchanged bearer lost its session: %d", rec.Code)
	}
	if err := gw.VirtualKeyManager().Delete(ctx, virtualKey.ID); err != nil {
		t.Fatal(err)
	}
	virtualKey.Key = "new-bearer"
	if err := gw.VirtualKeyManager().Create(ctx, virtualKey); err != nil {
		t.Fatal(err)
	}
	if rec := turn(followup); rec.Code != http.StatusBadRequest {
		t.Fatalf("replacement key reused the original session: %d", rec.Code)
	}

	// Changing runtime.type keeps the route id, URL, and VirtualKey allowlist:
	// the same request now selects the ACP backend using inline runtime config,
	// without touching the route or key.
	if err := gw.AgentManager().Update(ctx, "unified", agentpkg.Agent{
		ID:   "unified",
		Name: "Unified",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{
			Launcher: "unavailable", CWD: "/tmp", AllowedRoots: []string{"/tmp"},
		}},
	}); err != nil {
		t.Fatalf("switch runtime type: %v", err)
	}
	if rec := turn(`{"input":"hello","options":{"version":"v1","runtime":{"thread_id":"t1"}}}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("acp-runtime turn status = %d body = %q, want 502 from unavailable test launcher", rec.Code, rec.Body.String())
	}

	// A non-ready HTTP runtime fails closed before a southbound turn.
	if err := gw.AgentManager().Update(ctx, "unified", agentpkg.Agent{
		ID:      "unified",
		Name:    "Unified",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/.well-known/agent-card.json", Protocol: "a2a"}},
	}); err != nil {
		t.Fatalf("switch to http runtime: %v", err)
	}
	if rec := turn(`{"input":"hello"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("http-runtime turn status = %d, want 503 backend_unavailable", rec.Code)
	}

	// A disabled Agent stays a valid route target and fails pre-stream.
	if err := gw.AgentManager().Update(ctx, "unified", agentpkg.Agent{
		ID:       "unified",
		Name:     "Unified",
		Runtime:  agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/.well-known/agent-card.json", Protocol: "a2a"}},
		Disabled: true,
	}); err != nil {
		t.Fatalf("disable agent: %v", err)
	}
	if rec := turn(`{"input":"hello"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("disabled turn status = %d, want 400 agent_disabled", rec.Code)
	}

	// An Agent targeted by an AgentRouteConfig cannot be deleted.
	if err := gw.AgentManager().Delete(ctx, "unified"); err == nil {
		t.Fatal("delete targeted agent succeeded, want conflict")
	}

	// With agent dispatch disabled, kind=agent routes pass through untouched.
	disabledHandler := NewHandler(gw, nil, zap.NewNop(), HandlerOptions{})
	reqDisabled := httptest.NewRequest(http.MethodPost, "/agents/unified/turn", strings.NewReader(`{"input":"hello"}`))
	reqDisabled.Header.Set("Authorization", "Bearer "+virtualKey.Key)
	recDisabled := httptest.NewRecorder()
	if err := disabledHandler.Dispatch(recDisabled, reqDisabled, nil); err != nil {
		t.Fatalf("Dispatch with agent disabled: %v", err)
	}
	if recDisabled.Code != http.StatusNotFound {
		t.Fatalf("agent-disabled dispatch status = %d, want passthrough 404", recDisabled.Code)
	}
}

// agentRouteACPRuntime is a fake native ACP turn server injected through
// BootstrapOptions.ACPRuntime. It captures the owner key, translated runtime
// config, and turn request, and emits a minimal native event sequence.
type agentRouteACPRuntime struct {
	setupErr          error
	contextSession    string
	permissionDrained bool
	sessionID         string
	stopReason        string
	owner             string
	cfg               acpsession.Config
	req               acpsession.TurnRequest
	retirements       []string
}

func (r *agentRouteACPRuntime) ServeConfiguredTurn(ctx context.Context, owner string, cfg acpsession.Config, req acpsession.TurnRequest, emit acpsession.EventSink) error {
	r.owner, r.cfg, r.req = owner, cfg, req
	ids, _ := agentexecution.IdentitiesFromContext(ctx)
	r.contextSession = ids.SessionID
	if r.setupErr != nil {
		return r.setupErr
	}
	sessionID := r.sessionID
	if sessionID == "" {
		sessionID = "native-session"
	}
	if err := emit(acpsession.TurnEvent{Event: agentexecution.EventSession, SessionID: sessionID}); err != nil {
		return err
	}
	if err := emit(acpsession.TurnEvent{Event: agentexecution.EventContent, Text: "acp answer"}); err != nil {
		return err
	}
	reason := r.stopReason
	if reason == agentexecution.StopReasonPermissionRequired {
		if err := emit(acpsession.TurnEvent{Event: agentexecution.EventPermission, SessionID: sessionID,
			RequestID: "perm-test", Data: json.RawMessage(`{"options":[{"optionId":"allow","kind":"allow_once"}]}`)}); err != nil {
			return err
		}
	}
	if reason == "" {
		reason = "end_turn"
	}
	return emit(acpsession.TurnEvent{Event: agentexecution.EventDone, StopReason: reason})
}

func (r *agentRouteACPRuntime) RetireOwnerDeferred(ownerID, keep string) (int, func()) {
	r.retirements = append(r.retirements, ownerID+"|"+keep)
	return 0, func() {}
}

func (r *agentRouteACPRuntime) ResolvePermission(decision acpsession.PermissionDecision) error {
	r.permissionDrained = decision.RequestID == "perm-test" && decision.Outcome == "cancelled"
	return nil
}

// TestDispatchAgentRouteACPTurnSuccess proves the same AgentRouteConfig schema that
// executes a builtin Agent also executes an ACP Agent: dispatch resolves the
// Agent from the definition snapshot, the ACP backend translates the
// canonical agent-keyed runtime config snapshot (the per-request service-store
// read is pinned absent by gateway-level tests), decodes the v1 runtime
// options, and the turn streams the common event envelope.
func TestDispatchAgentRouteACPTurnSuccess(t *testing.T) {
	ctx := t.Context()
	backend, err := configstore.OpenBackend(ctx, "sqlite", configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatalf("open sqlite backend: %v", err)
	}
	if err := configschema.RegisterDefaultStores(backend); err != nil {
		t.Fatalf("register default stores: %v", err)
	}

	native := &agentRouteACPRuntime{}
	sink := &builtinCaptureSink{}
	gw := gateway.NewAgentGateway()
	if err := gw.Bootstrap(ctx, gateway.BootstrapOptions{
		ConfigStoreBackend: backend,
		UsageObserver:      usage.NewObserver(sink),
		ACPRuntime:         native,
	}); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	cwd := t.TempDir()
	if err := gw.AgentManager().Create(ctx, agentpkg.Agent{
		ID: "acp-agent", Name: "ACP Agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{
			Launcher: "opencode", CWD: cwd,
			AllowedRoots: []string{cwd}, DefaultModel: "model-a",
		}},
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	// Agent creation committed one definition generation, so the canonical
	// snapshot established this owner's accepted config fingerprint.
	if len(native.retirements) != 1 || native.retirements[0] == "acp-agent|" {
		t.Fatalf("accepted fingerprint was not established at agent create: %v", native.retirements)
	}

	if err := gw.AgentRouteResolver().CreateConfig(ctx, routecore.RouteConfig{
		ID: "acp", Kind: routecore.RouteKindAgent, Protocol: routecore.RouteProtocolAT,
		MatchPolicy:  routecore.RouteMatchPolicy{PathPrefix: "/agents/acp"},
		TargetPolicy: json.RawMessage(`{"kind":"agent","agent_id":"acp-agent"}`),
	}, ""); err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(gw, nil, zap.NewNop(), HandlerOptions{EnableAgent: true})

	body := `{"input":"hello","options":{"version":"v1","runtime":{"thread_id":"thread-1","model":"model-b"}}}`
	req := httptest.NewRequest(http.MethodPost, "/agents/acp/turn", strings.NewReader(body))
	rec := httptest.NewRecorder()
	if err := handler.Dispatch(rec, req, nil); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q body = %q, want SSE", ct, rec.Body.String())
	}
	sseBody := rec.Body.String()
	for _, marker := range []string{"event: session", "event: content", "acp answer", "event: done"} {
		if !strings.Contains(sseBody, marker) {
			t.Fatalf("SSE body missing %q:\n%s", marker, sseBody)
		}
	}

	// Every frame carries the common envelope with a monotonic run sequence.
	var envelope struct {
		AgentID  string `json:"agent_id"`
		RunID    string `json:"run_id"`
		Sequence uint64 `json:"sequence"`
	}
	frames := strings.Split(strings.TrimSpace(sseBody), "\n\n")
	sequences := make([]uint64, 0, len(frames))
	for _, frame := range frames {
		data := strings.SplitN(strings.SplitN(frame, "data: ", 2)[1], "\n", 2)[0]
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			t.Fatalf("decode envelope %q: %v", data, err)
		}
		if envelope.AgentID != "acp-agent" || !agentexecution.ValidRunID(envelope.RunID) {
			t.Fatalf("common envelope = %+v", envelope)
		}
		sequences = append(sequences, envelope.Sequence)
	}
	if len(sequences) < 3 {
		t.Fatalf("SSE frame count = %d, want at least session/content/done", len(sequences))
	}
	for i := 1; i < len(sequences); i++ {
		if sequences[i] != sequences[i-1]+1 {
			t.Fatalf("sequence is not monotonic across the run: %v", sequences)
		}
	}

	// The native runtime received the agent_id owner key, the canonical config
	// translated from inline Agent.runtime.acp, and the decoded v1 options.
	if native.owner != "acp-agent" {
		t.Fatalf("native owner = %q, want the agent_id owner key", native.owner)
	}
	if native.cfg.Launcher != "opencode" || native.cfg.DefaultModel != "model-a" || len(native.cfg.AllowedRoots) != 1 || native.cfg.AllowedRoots[0] != cwd {
		t.Fatalf("native runtime config = %+v", native.cfg)
	}
	if !strings.HasPrefix(native.req.ThreadID, "client:") || native.req.Model != "model-b" || native.req.Input != "hello" {
		t.Fatalf("native turn request = %+v", native.req)
	}
	if native.req.RunID == "" {
		t.Fatal("native turn request carries no gateway run id")
	}

	// kind=agent attribution persists in the ACP typed family.
	turnEvents := eventsOfType[usage.ACPUsageEvent](sink.events)
	if len(turnEvents) == 0 {
		t.Fatalf("no interaction events recorded: %#v", sink.events)
	}
	turnEvent := turnEvents[len(turnEvents)-1]
	if turnEvent.AgentID != "acp-agent" || turnEvent.RunID != native.req.RunID || turnEvent.RouteKind != "agent" || turnEvent.RouteProtocol != "at" || turnEvent.RuntimeType != "acp" {
		t.Fatalf("interaction event = %+v", turnEvent)
	}
	if turnEvent.LauncherID != "opencode" || turnEvent.Operation != "turn" ||
		turnEvent.ThreadID != "thread-1" || turnEvent.SessionID != "native-session" {
		t.Fatalf("typed acp extension = %+v", turnEvent)
	}

	native.sessionID = "new-session"
	fresh := `{"input":"restart","session_id":"native-session","options":{"version":"v1","runtime":{"thread_id":"thread-1","fresh_session":true}}}`
	freshReq := httptest.NewRequest(http.MethodPost, "/agents/acp/turn", strings.NewReader(fresh))
	freshRec := httptest.NewRecorder()
	if err := handler.Dispatch(freshRec, freshReq, nil); err != nil || freshRec.Code != http.StatusOK {
		t.Fatalf("fresh turn: %v %s", err, freshRec.Body.String())
	}
	freshEvents := eventsOfType[usage.ACPUsageEvent](sink.events)
	if got := freshEvents[len(freshEvents)-1].SessionID; got != native.sessionID {
		t.Fatalf("fresh session attributed to %q, want %q", got, native.sessionID)
	}
	native.sessionID = ""

	native.setupErr = acpsession.ErrCapacityExceeded
	failed := httptest.NewRecorder()
	if err := handler.Dispatch(failed, httptest.NewRequest(http.MethodPost, "/agents/acp/turn", strings.NewReader(fresh)), nil); err != nil || failed.Code != http.StatusTooManyRequests {
		t.Fatalf("fresh setup failure: %v %d %s", err, failed.Code, failed.Body.String())
	}
	failedEvents := eventsOfType[usage.ACPUsageEvent](sink.events)
	last := failedEvents[len(failedEvents)-1]
	if last.RunID != native.req.RunID || last.SessionID != "" || native.req.SessionID != "" || native.contextSession != "" {
		t.Fatalf("unbound turn: event=%+v native=%q context=%q", last, native.req.SessionID, native.contextSession)
	}
	var found bool
	for _, run := range gw.RunRegistry().List("acp-agent") {
		if run.RunID == native.req.RunID {
			found = run.State == agentexecution.RunStateFailed && run.SessionID == ""
		}
	}
	if !found {
		t.Fatal("missing unbound failed run")
	}
	native.setupErr = nil
	foreign := httptest.NewRecorder()
	unknown := strings.Replace(fresh, "native-session", "unknown-session", 1)
	if err := handler.Dispatch(foreign, httptest.NewRequest(http.MethodPost, "/agents/acp/turn", strings.NewReader(unknown)), nil); err != nil || foreign.Code != http.StatusNotFound {
		t.Fatalf("unexpected response for unknown session: %v %d", err, foreign.Code)
	}

	for _, reason := range []string{"cancelled", "permission_required"} {
		native.stopReason = reason
		req := httptest.NewRequest(http.MethodPost, "/agents/acp/turn", strings.NewReader(body))
		rec := httptest.NewRecorder()
		if err := handler.Dispatch(rec, req, nil); err != nil {
			t.Fatal(err)
		}
		events := eventsOfType[usage.ACPUsageEvent](sink.events)
		if got := events[len(events)-1].ResultStatus; got != reason {
			t.Fatalf("native outcome = %q, recorded = %q", reason, got)
		}
		var finished bool
		if reason == agentexecution.StopReasonPermissionRequired {
			got := rec.Body.String()
			if !strings.Contains(got, "event: permission") || !strings.Contains(got, "event: done") ||
				!strings.Contains(got, `"sequence":4`) || !strings.Contains(got, `"stop_reason":"permission_required"`) || strings.Contains(got, "event: error") {
				t.Fatalf("expected terminal permission_required, got %s", got)
			}
			if !native.permissionDrained || len(gw.PermissionBroker().List("acp-agent")) != 0 {
				t.Fatal("left an active-stream permission pending")
			}
		}
		for _, run := range gw.RunRegistry().List("acp-agent") {
			if run.RunID == native.req.RunID {
				finished = !run.FinishedAt.IsZero() && run.StopReason == reason
				if reason == agentexecution.StopReasonPermissionRequired && run.State != agentexecution.RunStateCompleted {
					t.Fatalf("unexpected run state: %+v", run)
				}
			}
		}
		if !finished {
			t.Fatalf("ACP run remained active or lost terminal reason %q", reason)
		}
	}
}

func TestDispatchAgentOptionalCapabilitiesAndPreBackendRejections(t *testing.T) {
	ctx := t.Context()
	store, err := configstore.OpenBackend(ctx, "sqlite", configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatalf("open sqlite backend: %v", err)
	}
	if err := configschema.RegisterDefaultStores(store); err != nil {
		t.Fatalf("register default stores: %v", err)
	}

	fake := &agentHandlerCapabilityBackend{Backend: executiontest.NewBackend(agentpkg.RuntimeTypeHTTP)}
	fake.CapabilitiesResult = agentexecution.Capabilities{
		Executable: true,
		Sessions:   agentexecution.SessionCapabilities{Transcript: true},
		Permissions: agentexecution.PermissionCapabilities{
			Interactive: true,
			ResumeMode:  agentexecution.PermissionResumeActiveStream,
		},
	}
	gw := gateway.NewAgentGateway()
	if err := gw.Bootstrap(ctx, gateway.BootstrapOptions{ConfigStoreBackend: store, HTTPBackend: fake}); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	a := agentpkg.Agent{
		ID:      "capable",
		Name:    "Capable",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeHTTP, HTTP: &agentpkg.HTTPRuntime{CardURL: "https://example.com/.well-known/agent-card.json", Protocol: "a2a"}},
	}
	if err := gw.AgentManager().Create(ctx, a); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	routeID := createAgentRoute(t, gw, a.ID, "/agents/capable", false)
	handler := NewHandler(gw, nil, zap.NewNop(), HandlerOptions{EnableAgent: true})

	permission := httptest.NewRequest(http.MethodPost, "/agents/capable/permission", strings.NewReader(`{"request_id":" perm-1 ","outcome":" selected ","option_id":" allow "}`))
	recPermission := httptest.NewRecorder()
	if err := handler.Dispatch(recPermission, permission, nil); err != nil {
		t.Fatalf("Dispatch permission: %v", err)
	}
	if recPermission.Code != http.StatusOK || len(fake.permissionCalls) != 1 {
		t.Fatalf("permission status/calls = %d/%d, body = %q", recPermission.Code, len(fake.permissionCalls), recPermission.Body.String())
	}
	if got := fake.permissionCalls[0]; got.RequestID != "perm-1" || got.Outcome != "selected" || got.OptionID != "allow" {
		t.Fatalf("permission decision = %+v, want trimmed active-stream decision", got)
	}

	transcript := httptest.NewRequest(http.MethodGet, "/agents/capable/sessions/session-%2541/transcript?cwd=%2Fworkspace", nil)
	recTranscript := httptest.NewRecorder()
	if err := handler.Dispatch(recTranscript, transcript, nil); err != nil {
		t.Fatalf("Dispatch transcript: %v", err)
	}
	if recTranscript.Code != http.StatusOK || len(fake.transcriptCalls) != 1 {
		t.Fatalf("transcript status/calls = %d/%d, body = %q", recTranscript.Code, len(fake.transcriptCalls), recTranscript.Body.String())
	}
	if got := fake.transcriptCalls[0]; got.SessionID != "session-%41" || got.CWD != "/workspace" {
		t.Fatalf("transcript request = %+v", got)
	}
	var transcriptBody agentexecution.TranscriptResponse
	if err := json.Unmarshal(recTranscript.Body.Bytes(), &transcriptBody); err != nil {
		t.Fatalf("decode transcript response: %v", err)
	}
	if transcriptBody.SessionID != "session-%41" || len(transcriptBody.Messages) != 1 || transcriptBody.Messages[0].Text != "saved reply" {
		t.Fatalf("transcript response = %+v", transcriptBody)
	}

	fake.SetCapabilities(agentexecution.Capabilities{Executable: false}, nil)
	nonExecutableTurn := httptest.NewRequest(http.MethodPost, "/agents/capable/turn", strings.NewReader(`{"input":"hello"}`))
	recNonExecutable := httptest.NewRecorder()
	if err := handler.Dispatch(recNonExecutable, nonExecutableTurn, nil); err != nil {
		t.Fatalf("Dispatch non-executable turn: %v", err)
	}
	if recNonExecutable.Code != http.StatusNotImplemented || len(fake.TurnCalls()) != 0 {
		t.Fatalf("non-executable status/ServeTurn calls = %d/%d, body = %q", recNonExecutable.Code, len(fake.TurnCalls()), recNonExecutable.Body.String())
	}
	fake.SetCapabilities(agentexecution.Capabilities{Executable: true}, nil)

	a.Disabled = true
	if err := gw.AgentManager().Update(ctx, a.ID, a); err != nil {
		t.Fatalf("disable agent: %v", err)
	}
	disabledTurn := httptest.NewRequest(http.MethodPost, "/agents/capable/turn", strings.NewReader(`{"input":"hello"}`))
	recDisabled := httptest.NewRecorder()
	if err := handler.Dispatch(recDisabled, disabledTurn, nil); err != nil {
		t.Fatalf("Dispatch disabled turn: %v", err)
	}
	if recDisabled.Code != http.StatusBadRequest || len(fake.TurnCalls()) != 0 {
		t.Fatalf("disabled status/ServeTurn calls = %d/%d, body = %q", recDisabled.Code, len(fake.TurnCalls()), recDisabled.Body.String())
	}

	if err := gw.AgentRouteResolver().DeleteConfig(ctx, routeID); err != nil {
		t.Fatalf("delete targeting route: %v", err)
	}
	if err := gw.AgentManager().Delete(ctx, a.ID); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	missingTurn := httptest.NewRequest(http.MethodPost, "/agents/capable/turn", strings.NewReader(`{"input":"hello"}`))
	recMissing := httptest.NewRecorder()
	if err := handler.Dispatch(recMissing, missingTurn, nil); err != nil {
		t.Fatalf("Dispatch missing-agent turn: %v", err)
	}
	if recMissing.Code != http.StatusNotFound || len(fake.TurnCalls()) != 0 {
		t.Fatalf("missing status/ServeTurn calls = %d/%d, body = %q", recMissing.Code, len(fake.TurnCalls()), recMissing.Body.String())
	}
}
