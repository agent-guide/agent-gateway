package runtimebackend

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/agent-guide/agent-gateway/pkg/acp"
	acplauncher "github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	builtinhost "github.com/agent-guide/agent-gateway/pkg/agent/builtin"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/credential"
	"go.uber.org/zap"
)

// AssemblyOptions injects application capabilities without depending on Gateway.
// Registry, Runs and Permissions remain owned by the application lifecycle.
type AssemblyOptions struct {
	Agents       *agentpkg.Manager
	Credentials  *credential.Manager
	Builtin      builtinhost.Config
	Registry     *agentexecution.Registry
	Controls     RuntimeControls
	ACP          acp.PoolConfig
	ACPLaunchers acplauncher.Launchers
	ACPRuntime   ACPTurnServer
	HTTPBackend  agentexecution.Backend
}

// Set owns concrete runtime resources and their single definition listeners.
// Native proxy and common HTTP turns use this same HTTP manager.
type Set struct {
	ACP     *acpsession.Manager
	HTTP    *HTTPRuntimeManager
	Builtin *builtinhost.Host
	acp     *ACPBackend
	once    sync.Once
	err     error
}

type publishedAgents struct{ manager *agentpkg.Manager }

func (p publishedAgents) Get(_ context.Context, id string) (agentpkg.Agent, error) {
	a, ok := p.manager.GetSnapshot(id)
	if !ok {
		return agentpkg.Agent{}, agentpkg.ErrAgentNotConfigured
	}
	return a, p.manager.CheckExecution(a)
}

func (c RuntimeControls) retireBuiltin(id string, removed bool) agentpkg.DefinitionCleanup {
	expire := c.Permissions.ClaimAgent(id)
	var cancel agentpkg.DefinitionCleanup
	if removed {
		cancel = claimRunCancellation(c.Runs, c.Logger, id)
	}
	return func(ctx context.Context) {
		expire(agentexecution.WithPermissionSource(ctx, "definition_update"))
		if cancel != nil {
			cancel(ctx)
		}
	}
}

func claimRunCancellation(runs *agentexecution.RunRegistry, logger *zap.Logger, id string) agentpkg.DefinitionCleanup {
	cancel := runs.ClaimAgentCancellation(id)
	return func(ctx context.Context) {
		if err := cancel(ctx); err != nil && logger != nil {
			logger.Error("cancel retired Agent runs", zap.String("agent_id", id), zap.Error(err))
		}
	}
}

func Assemble(ctx context.Context, opts AssemblyOptions) (_ *Set, result error) {
	manager, err := acpsession.NewManagerWithPool(opts.ACP)
	if err != nil {
		return nil, err
	}
	set := &Set{ACP: manager, HTTP: NewHTTPRuntimeManager(opts.Agents, opts.Credentials, nil, opts.Controls.Logger)}
	defer func() {
		if result != nil {
			_ = set.CloseContext(context.Background())
		}
	}()
	if opts.Agents != nil {
		opts.Builtin.Agents = publishedAgents{opts.Agents}
		opts.Builtin.RetireDefinition = opts.Controls.retireBuiltin
		set.Builtin = builtinhost.NewHost(opts.Builtin)
		opts.Controls.CheckExecution = opts.Agents.CheckExecution
	}
	server := ACPTurnServer(set.ACP)
	if opts.ACPRuntime != nil {
		server = opts.ACPRuntime
	}
	acp := NewACPBackend(server, opts.Controls)
	acp.pool = opts.ACP
	set.acp = acp
	if opts.ACPLaunchers != nil {
		acp.launchers = opts.ACPLaunchers
	}
	backends := []agentexecution.Backend{acp}
	if set.Builtin != nil {
		builtinBackend := NewBuiltinBackend(set.Builtin, opts.Controls)
		backends = append(backends, builtinBackend)
	}
	http := agentexecution.Backend(NewHTTPBackend(set.HTTP, opts.Controls))
	if opts.HTTPBackend != nil {
		http = opts.HTTPBackend
	}
	backends = append(backends, http)
	if opts.Registry == nil {
		return nil, fmt.Errorf("agent runtime registry is required")
	}
	if err := opts.Registry.RegisterAll(backends...); err != nil {
		return nil, fmt.Errorf("register agent runtime backends: %w", err)
	}
	if opts.Agents != nil {
		if set.Builtin != nil {
			opts.Agents.AddDefinitionListener(set.Builtin.PrepareDefinitions)
			cleanup := set.Builtin.PrepareDefinitions(ctx, opts.Agents.Snapshot())()
			if cleanup != nil {
				cleanup(ctx)
			}
		}
		opts.Agents.AddDefinitionListener(acp.PrepareRuntimeConfigs)
		acp.RefreshRuntimeConfigs(ctx, opts.Agents.Snapshot())
		opts.Agents.AddDefinitionListener(set.HTTP.PrepareRuntimeConfigs)
		set.HTTP.RefreshRuntimeConfigs(ctx, opts.Agents.Snapshot())
		if opts.Credentials != nil {
			opts.Credentials.AddListener(set.HTTP)
		}
	}
	return set, nil
}

// PrepareACPLaunchers prepares an ACP-only update under the Agent mutation lock.
func (s *Set) PrepareACPLaunchers(ctx context.Context, agents []agentpkg.Agent, launchers acplauncher.Launchers) agentpkg.DefinitionCommit {
	return s.acp.prepareRuntimeConfigs(ctx, agents, launchers)
}

// CloseContext is called after shared run/permission controls stop admission.
func (s *Set) CloseContext(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.once.Do(func() {
		if s.Builtin != nil {
			s.err = s.Builtin.CloseContext(ctx)
		}
		s.ACP.Close()
		s.err = errors.Join(s.err, s.HTTP.CloseContext(ctx))
	})
	return s.err
}
