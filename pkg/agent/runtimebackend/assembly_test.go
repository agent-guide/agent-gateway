package runtimebackend

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/acp"
	"github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	"github.com/agent-guide/agent-gateway/pkg/acp/session"
	"github.com/agent-guide/agent-gateway/pkg/agent"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
)

func TestAssemblySharesControlsAndHTTPGeneration(t *testing.T) {
	registry := agentexecution.NewRegistry()
	controls := RuntimeControls{Runs: agentexecution.NewRunRegistry(), Permissions: agentexecution.NewPermissionBroker()}
	set, err := Assemble(t.Context(), AssemblyOptions{Agents: agent.NewManager(nil), Registry: registry, Controls: controls})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.CloseContext(t.Context()) })
	native, err := registry.Resolve(agent.RuntimeTypeACP)
	if err != nil {
		t.Fatal(err)
	}
	builtin, err := registry.Resolve(agent.RuntimeTypeBuiltin)
	if err != nil {
		t.Fatal(err)
	}
	http, err := registry.Resolve(agent.RuntimeTypeHTTP)
	if err != nil {
		t.Fatal(err)
	}
	acpBackend, builtinBackend, httpBackend := native.(*ACPBackend), builtin.(*BuiltinBackend), http.(*HTTPBackend)
	if acpBackend.runs != controls.Runs || builtinBackend.runs != controls.Runs || httpBackend.runs != controls.Runs {
		t.Fatal("assembly duplicated run controls")
	}
	if acpBackend.permissions != controls.Permissions || builtinBackend.permissions != controls.Permissions {
		t.Fatal("assembly duplicated permission broker")
	}
	if httpBackend.manager != set.HTTP {
		t.Fatal("common and native HTTP have different generations")
	}
	if acpBackend.runtime != set.ACP || builtinBackend.host != set.Builtin {
		t.Fatal("assembly lost runtime ownership")
	}
}

func TestRestoringACPPoolSettingsDoesNotReadmitOldRequests(t *testing.T) {
	m := session.NewManager()
	t.Cleanup(m.Close)
	b := NewACPBackend(m)
	b.launchers = launcher.Launchers{"test": {Command: t.TempDir() + "/absent"}}
	def := &agent.ACPRuntime{Launcher: "test", CWD: t.TempDir()}
	a := agent.Agent{ID: "test", Runtime: agent.Runtime{Type: "acp", ACP: def}}
	publish := func(limit int) acpAgentConfig {
		def.MaxInstances = limit
		b.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
		entry, err := b.agentRuntimeConfig(a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	old := publish(1)
	publish(2)
	current := publish(1)
	turn := func(entry acpAgentConfig) error {
		return m.ServeConfiguredTurn(t.Context(), a.ID, entry.config, session.TurnRequest{ThreadID: "thread", Input: "hello"}, nil)
	}
	if err := turn(old); !errors.Is(err, session.ErrRuntimeConfigRetired) {
		t.Errorf("stale turn reached the launcher: %v", err)
	}
	if _, err := m.ListConfiguredSessions(t.Context(), a.ID, old.config, session.ListSessionsRequest{}); !errors.Is(err, session.ErrRuntimeConfigRetired) {
		t.Errorf("stale reader reached the launcher: %v", err)
	}
	if err := turn(current); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected current turn to reach the missing executable: %v", err)
	}
}

func TestACPPoolDefaultsAreResolvedBeforeFingerprinting(t *testing.T) {
	for _, pool := range []acp.PoolConfig{{}, {DefaultIdleTTL: 10 * time.Second, DefaultMaxInstances: 3, MaxTotalInstances: 4}} {
		set, err := Assemble(t.Context(), AssemblyOptions{Registry: agentexecution.NewRegistry(), ACP: pool})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = set.CloseContext(t.Context()) })
		def := &agent.ACPRuntime{Launcher: "opencode", CWD: t.TempDir()}
		a := agent.Agent{ID: "test", Runtime: agent.Runtime{Type: "acp", ACP: def}}
		publish := func() acpAgentConfig {
			set.acp.RefreshRuntimeConfigs(t.Context(), []agent.Agent{a})
			entry, err := set.acp.agentRuntimeConfig(a.ID)
			if err != nil {
				t.Fatal(err)
			}
			return entry
		}
		want := pool.WithDefaults()
		inherited := publish()
		if inherited.config.IdleTTL != want.DefaultIdleTTL || inherited.config.MaxInstances != want.DefaultMaxInstances || set.ACP.PoolStats().Limit != want.MaxTotalInstances {
			t.Fatalf("incorrect resolved pool: %+v, %+v", inherited.config, set.ACP.PoolStats())
		}
		if def.IdleTTL != nil || def.MaxInstances != 0 {
			t.Fatal("defaults leaked into Agent definition")
		}
		def.IdleTTL = &want.DefaultIdleTTL
		def.MaxInstances = want.DefaultMaxInstances
		if same := publish(); same.config.Generation != inherited.config.Generation {
			t.Fatal("equivalent effective settings retired the generation")
		}
		zero := time.Duration(0)
		def.IdleTTL = &zero
		def.MaxInstances = 7
		override := publish()
		if override.config.Generation == inherited.config.Generation || override.config.IdleTTL != 0 || override.config.MaxInstances != 7 {
			t.Fatalf("lost explicit override: %+v", override)
		}
	}
}
