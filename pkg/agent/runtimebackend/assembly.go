package runtimebackend

import (
	"context"
	"errors"
	"fmt"
	"sync"

	acplauncher "github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
	agentpkg "github.com/agent-guide/agent-gateway/pkg/agent"
	builtinhost "github.com/agent-guide/agent-gateway/pkg/agent/builtin"
	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
	"github.com/agent-guide/agent-gateway/pkg/credential"
)

// AssemblyOptions injects application capabilities without depending on Gateway.
// Registry, Runs and Permissions remain owned by the application lifecycle.
type AssemblyOptions struct {
	Agents       *agentpkg.Manager
	Credentials  *credential.Manager
	Builtin      builtinhost.Config
	Registry     *agentexecution.Registry
	Controls     RuntimeControls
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

func Assemble(ctx context.Context, opts AssemblyOptions) (_ *Set, result error) {
	set := &Set{ACP: acpsession.NewManager(), HTTP: NewHTTPRuntimeManager(opts.Agents, opts.Credentials, nil, opts.Controls.Logger)}
	defer func() {
		if result != nil {
			_ = set.CloseContext(context.Background())
		}
	}()
	if opts.Agents != nil {
		opts.Builtin.Agents = publishedAgents{opts.Agents}
		set.Builtin = builtinhost.NewHost(opts.Builtin)
		opts.Controls.CheckExecution = opts.Agents.CheckExecution
	}
	server := ACPTurnServer(set.ACP)
	if opts.ACPRuntime != nil {
		server = opts.ACPRuntime
	}
	var builtinBackend *BuiltinBackend
	acp := NewACPBackend(server, opts.Controls)
	set.acp = acp
	if opts.ACPLaunchers != nil {
		acp.launchers = opts.ACPLaunchers
	}
	backends := []agentexecution.Backend{acp}
	if set.Builtin != nil {
		builtinBackend = NewBuiltinBackend(set.Builtin, opts.Controls)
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
			previous := opts.Agents.Snapshot()
			listener := func(ctx context.Context, agents []agentpkg.Agent) agentpkg.DefinitionCommit {
				commit := set.Builtin.PrepareDefinitions(ctx, agents)
				var changed []string
				for _, old := range previous {
					if old.Runtime.Type != agentpkg.RuntimeTypeBuiltin {
						continue
					}
					same := false
					for _, next := range agents {
						if next.ID == old.ID && next.Runtime.Type == agentpkg.RuntimeTypeBuiltin && !next.Disabled && next.UpdatedAt.Equal(old.UpdatedAt) {
							same = true
							break
						}
					}
					if !same {
						changed = append(changed, old.ID)
					}
				}
				return func() agentpkg.DefinitionCleanup {
					cleanup := commit()
					var claimed []func(context.Context) int
					var continuations []func()
					for _, id := range changed {
						if opts.Controls.Permissions != nil {
							claimed = append(claimed, opts.Controls.Permissions.ClaimAgent(id))
						}
						continuations = append(continuations, builtinBackend.claimAgentContinuations(id))
					}
					previous = agents
					return func(ctx context.Context) {
						for _, expire := range claimed {
							expire(agentexecution.WithPermissionSource(ctx, "definition_update"))
						}
						for _, expire := range continuations {
							expire()
						}

						if cleanup != nil {
							cleanup(ctx)
						}
					}
				}
			}
			opts.Agents.AddDefinitionListener(listener)
			cleanup := listener(ctx, previous)()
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
