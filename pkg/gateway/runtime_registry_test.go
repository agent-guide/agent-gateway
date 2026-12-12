package gateway

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/agent-guide/agent-gateway/pkg/agent"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/agent/execution/executiontest"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
	configschema "github.com/agent-guide/agent-gateway/pkg/configstore/schema"
	configstoresqlite "github.com/agent-guide/agent-gateway/pkg/configstore/sqlite"
)

func TestAgentGatewayOwnsRuntimeRegistry(t *testing.T) {
	t.Parallel()

	gateway := NewAgentGateway()
	if gateway.RuntimeRegistry() == nil {
		t.Fatal("RuntimeRegistry() = nil")
	}
}

func TestAgentGatewayBootstrapRegistersLinkedNativeBackends(t *testing.T) {
	ctx := t.Context()
	store, err := configstore.OpenBackend(ctx, "sqlite", configstoresqlite.Config{SQLitePath: t.TempDir() + "/config.db"}, nil)
	if err != nil {
		t.Fatalf("OpenBackend: %v", err)
	}
	if err := configschema.RegisterDefaultStores(store); err != nil {
		t.Fatalf("RegisterDefaultStores: %v", err)
	}
	gateway := NewAgentGateway()
	if err := gateway.Bootstrap(ctx, BootstrapOptions{ConfigStoreBackend: store}); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	got := gateway.RuntimeRegistry().RuntimeTypes()
	if len(got) != 3 || got[0] != agent.RuntimeTypeACP || got[1] != agent.RuntimeTypeBuiltin || got[2] != agent.RuntimeTypeHTTP {
		t.Fatalf("runtime types = %v, want [acp builtin http]", got)
	}
}

func TestAgentGatewayResetReplacesRuntimeRegistry(t *testing.T) {
	t.Parallel()

	gateway := NewAgentGateway()
	backend := executiontest.NewBackend("fake")
	if err := gateway.RuntimeRegistry().Register(backend); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	old := gateway.RuntimeRegistry()
	gateway.Reset()
	current := gateway.RuntimeRegistry()
	if current == nil || current == old {
		t.Fatal("Reset() did not install a fresh runtime registry")
	}
	if _, err := current.Resolve("fake"); !errors.Is(err, agentexecution.ErrRuntimeNotExecutable) {
		t.Fatalf("Resolve(fake) after Reset error = %v", err)
	}
}

// Gateway owns orchestration; concrete backend continuation storage is covered
// inside runtimebackend without introducing a reverse dependency on this package.
type shutdownBackend struct {
	*executiontest.Backend
	expired int
}

func (*shutdownBackend) ValidateContinuationDecision(string, agentexecution.PendingPermission, agentexecution.PermissionDecision) error {
	return nil
}
func (b *shutdownBackend) ExpireContinuation(context.Context, string) error {
	b.expired++
	return nil
}

func TestAgentGatewayCloseLeavesNoExpiryWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewAgentGateway()
		g.Close()
		// The fresh broker installed for reuse has no owner after Close.
		// The test bubble must be able to exit with no live goroutines.
	})
}

func TestAgentGatewayResetDrainsStagedDecision(t *testing.T) {
	g := NewAgentGateway()
	old := g.PermissionBroker()
	backend := &shutdownBackend{Backend: executiontest.NewBackend(agent.RuntimeTypeBuiltin)}
	if err := g.RuntimeRegistry().Register(backend); err != nil {
		t.Fatal(err)
	}
	info := agentexecution.PendingPermission{RequestID: "permission", AgentID: "a", RuntimeType: agent.RuntimeTypeBuiltin,
		RunID: "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ResumeMode: agentexecution.PermissionResumeNewStream}
	if _, err := old.Register(info, "continuation", backend); err != nil {
		t.Fatal(err)
	}
	if err := old.Resolve(t.Context(), info.AgentID, agentexecution.PermissionDecision{RequestID: info.RequestID, Outcome: "cancel"}); err != nil {
		t.Fatal(err)
	}
	g.Reset()
	if backend.expired != 1 {
		t.Fatalf("staged decision expired %d times", backend.expired)
	}
	if g.PermissionBroker() == old || len(old.List("a")) != 0 {
		t.Fatal("broker ownership was not retired")
	}
	info.RequestID = "late"
	if _, err := old.Register(info, "late", backend); !errors.Is(err, agentexecution.ErrBackendUnavailable) {
		t.Fatalf("old broker admitted continuation: %v", err)
	}
}
