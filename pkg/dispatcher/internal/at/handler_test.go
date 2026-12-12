package at

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/agent/execution/executiontest"
)

type agentHandlerCapabilityBackend struct {
	*executiontest.Backend
	transcriptCalls []agentexecution.TranscriptRequest
	permissionCalls int
}

func (b *agentHandlerCapabilityBackend) ResolvePermission(context.Context, agentpkg.Agent, agentexecution.PermissionDecision) error {
	b.permissionCalls++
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

func TestServeAgentPermissionDecodeFailureMarksTypedError(t *testing.T) {
	sink := &usage.InMemorySink{}
	span, ctx := usage.NewObserver(sink).Begin(t.Context(), usage.InteractionDimensions{
		RouteKind: "agent", AgentID: "acp-agent", RuntimeType: agentpkg.RuntimeTypeACP,
	})
	a := agentpkg.Agent{
		ID: "acp-agent",
		Runtime: agentpkg.Runtime{Type: agentpkg.RuntimeTypeACP, ACP: &agentpkg.ACPRuntime{
			Launcher: "opencode",
		}},
	}
	backend := &agentHandlerCapabilityBackend{Backend: executiontest.NewBackend(agentpkg.RuntimeTypeACP)}
	caps := agentexecution.Capabilities{Executable: true, Permissions: agentexecution.PermissionCapabilities{
		Interactive: true, ResumeMode: agentexecution.PermissionResumeActiveStream,
	}}
	req := httptest.NewRequest(http.MethodPost, "/agents/acp/permission", strings.NewReader(`{"request_id":`)).WithContext(ctx)
	rec := httptest.NewRecorder()

	err := serveAgentPermission(rec, req, backend, a, caps)
	if err != nil {
		t.Fatalf("serveAgentPermission: %v", err)
	}
	span.Finish(usage.InteractionOutcome{Success: false, StatusCode: rec.Code})

	event := sink.Events[0].(usage.ACPUsageEvent)
	if rec.Code != http.StatusBadRequest || event.Success || event.Operation != "permission" || event.ResultStatus != "error" || event.ErrorType != string(agentexecution.ErrorInvalidRequest) {
		t.Fatalf("malformed permission status/event = %d/%+v", rec.Code, event)
	}
}

func TestServeAgentPermissionValidatesCompleteRequestBody(t *testing.T) {
	const decision = `{"request_id":"permission-1","outcome":"selected","option_id":"allow"}`
	for _, tc := range []struct {
		name   string
		body   string
		status int
		calls  int
	}{
		{"null", "null", http.StatusBadRequest, 0},
		{"conflicting options", `{"request_id":"p","outcome":"selected","option_id":"deny","OPTION_ID":"allow"}`, http.StatusBadRequest, 0},
		{"trailing JSON", decision + ` {}`, http.StatusBadRequest, 0},
		{"oversized", decision + strings.Repeat(" ", maxRequestBodyBytes+1-len(decision)), http.StatusRequestEntityTooLarge, 0},
		{"at limit", decision + strings.Repeat(" ", maxRequestBodyBytes-len(decision)), http.StatusOK, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &agentHandlerCapabilityBackend{Backend: executiontest.NewBackend(agentpkg.RuntimeTypeACP)}
			caps := agentexecution.Capabilities{Permissions: agentexecution.PermissionCapabilities{
				Interactive: true, ResumeMode: agentexecution.PermissionResumeActiveStream,
			}}
			req := httptest.NewRequest(http.MethodPost, "/agents/acp/permission", strings.NewReader(tc.body))
			req.ContentLength = -1
			rec := httptest.NewRecorder()
			if err := serveAgentPermission(rec, req, backend, agentpkg.Agent{}, caps); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.status || backend.permissionCalls != tc.calls {
				t.Fatalf("status=%d calls=%d, want %d and %d", rec.Code, backend.permissionCalls, tc.status, tc.calls)
			}
		})
	}
}

func TestAgentRouteSessionReadsCanDiscoverCapabilities(t *testing.T) {
	backend := &agentHandlerCapabilityBackend{Backend: executiontest.NewBackend(agentpkg.RuntimeTypeACP)}
	a := agentpkg.Agent{ID: "worker"}
	req := httptest.NewRequest(http.MethodGet, "/agents/worker/sessions", nil)
	caps := agentexecution.Capabilities{Sessions: agentexecution.SessionCapabilities{DiscoveryPending: true}}

	list := httptest.NewRecorder()
	if err := serveAgentSessions(list, req, backend, a, caps); err != nil || list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "discovered") {
		t.Fatalf("first session list status=%d body=%s err=%v", list.Code, list.Body, err)
	}
	transcript := httptest.NewRecorder()
	if err := serveAgentTranscript(transcript, req, backend, a, "discovered", caps); err != nil || transcript.Code != http.StatusOK || len(backend.transcriptCalls) != 1 {
		t.Fatalf("first transcript status=%d body=%s err=%v", transcript.Code, transcript.Body, err)
	}
}

func TestOversizedTurnIsRejectedBeforeDispatch(t *testing.T) {
	// Include a complete valid object in the first 4 MiB, then overflow
	// while checking for the end of an unknown-length request.
	const turn = `{"input":"hi"}`
	raw := turn + strings.Repeat(" ", maxRequestBodyBytes+1-len(turn))
	for _, runtime := range []string{agentpkg.RuntimeTypeBuiltin, agentpkg.RuntimeTypeACP, agentpkg.RuntimeTypeHTTP} {
		t.Run(runtime, func(t *testing.T) {
			a := agentpkg.Agent{ID: "worker", Runtime: agentpkg.Runtime{Type: runtime}}
			req := httptest.NewRequest(http.MethodPost, "/turn", strings.NewReader(raw))
			req.ContentLength = -1
			rec := httptest.NewRecorder()
			if err := (&handler{}).serveAgentTurn(rec, req, nil, a); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("oversize status = %d, body = %s", rec.Code, rec.Body.String())
			}
		})
	}
}
