package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBuiltinRuntimeRejectsMisspelledOrDuplicatePolicies(t *testing.T) {
	for _, policy := range []string{
		`"permission":{"mode":"interactive"}`,
		`"permissions":{"mod":"interactive"}`,
		`"permissions":{"mode":"interactive","mode":"auto_approve"}`,
		`"permissions":{"mode":"interactive","Mode":"auto_approve"}`,
		`"permissions":{"mode":"interactive"},"PERMISSIONS":null`,
		`"tools":[{"connector_id":"orders","tools":["list"],"Tools":[]}]`,
		`"limits":{"max_concurrent_turn":1}`,
		`"topology":{"kind":"sequential","sub_agents":[{"name":"child","tool":[]}]}`,
	} {
		var a Agent
		raw := `{"runtime":{"type":"builtin","builtin":{"model":{"llm_route_id":"r"},` + policy + `}}}`
		if err := json.Unmarshal([]byte(raw), &a); err == nil {
			t.Errorf("accepted %s", policy)
		}
	}
	var b BuiltinRuntime
	if err := json.Unmarshal([]byte(`{"permissions":{"mode":"interactive"}}`), &b); err != nil || !b.Permissions.Interactive() {
		t.Fatalf("interactive policy: %+v, %v", b.Permissions, err)
	}
}

func validBuiltinAgent() Agent {
	return Agent{
		ID:   "triage",
		Name: "Triage",
		Runtime: Runtime{
			Type: RuntimeTypeBuiltin,
			Builtin: &BuiltinRuntime{
				Model:    BuiltinModel{LLMRouteID: "chat-main", Model: "smart"},
				Topology: BuiltinTopology{Kind: TopologyKindSingle},
				Tools:    []BuiltinToolSelection{{ConnectorID: "fs", Tools: []string{"read_file"}}},
			},
		},
		Routes:    Routes{LLMRouteIDs: []string{"chat-main"}},
		Resources: Resources{ConnectorIDs: []string{"fs"}},
	}
}

func TestBuiltinAgentValidates(t *testing.T) {
	a := validBuiltinAgent()
	a.Normalize()
	if err := a.Validate(); err != nil {
		t.Fatalf("Validate() error = %v, want nil", err)
	}
}

func TestBuiltinToolNamesCannotNormalizeToTheWholeCatalog(t *testing.T) {
	for _, names := range [][]string{{""}, {"  "}, {"read_file", "\t"}} {
		for _, kind := range []string{TopologyKindSingle, TopologyKindSequential, TopologyKindPlanExecute} {
			a := validBuiltinAgent()
			b := a.Runtime.Builtin
			b.Tools[0].Tools = names
			b.Topology.Kind = kind
			switch kind {
			case TopologyKindSequential:
				b.Topology.SubAgents = []BuiltinSubAgent{{Name: "worker", Tools: b.Tools}}
				b.Tools = nil
			case TopologyKindPlanExecute:
				b.Topology.PlanExecute = &BuiltinPlanExecute{Executor: &BuiltinPlanExecuteRole{Tools: b.Tools}}
				b.Tools = nil
			}
			a.Normalize()
			if err := a.Validate(); err == nil || !strings.Contains(err.Error(), "tool names") {
				t.Fatalf("%s names %q: %v", kind, names, err)
			}
		}
	}
	a := validBuiltinAgent()
	a.Runtime.Builtin.Tools[0].Tools = []string{}
	a.Normalize()
	if err := a.Validate(); err != nil {
		t.Fatalf("explicit catalog selection: %v", err)
	}
}

func TestBuiltinValidationRules(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Agent)
		wantErr string
	}{
		{
			name:    "model route must be bound in routes.llm_route_ids",
			mutate:  func(a *Agent) { a.Routes.LLMRouteIDs = nil },
			wantErr: "must appear in routes.llm_route_ids",
		},
		{
			name:    "tool service must be bound in resources.connector_ids",
			mutate:  func(a *Agent) { a.Resources.ConnectorIDs = nil },
			wantErr: "must appear in resources.connector_ids",
		},
		{
			name:    "missing model route id",
			mutate:  func(a *Agent) { a.Runtime.Builtin.Model.LLMRouteID = "" },
			wantErr: "model.llm_route_id is required",
		},
		{
			name: "supervisor requires sub agents",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindSupervisor}
			},
			wantErr: "requires at least one sub_agent",
		},
		{
			name: "planexecute must not declare sub agents",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute, SubAgents: []BuiltinSubAgent{{Name: "x"}}}
			},
			wantErr: "must not declare sub_agents",
		},
		{
			name: "plan_execute block is planexecute-only",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindDeep, PlanExecute: &BuiltinPlanExecute{}}
			},
			wantErr: "only meaningful for kind planexecute",
		},
		{
			name: "planexecute role model must be a bound route",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute, PlanExecute: &BuiltinPlanExecute{
					Planner: &BuiltinPlanExecuteRole{Model: &BuiltinModel{LLMRouteID: "unbound-route"}},
				}}
			},
			wantErr: "must appear in routes.llm_route_ids",
		},
		{
			name: "planexecute planner must not carry tools",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute, PlanExecute: &BuiltinPlanExecute{
					Planner: &BuiltinPlanExecuteRole{Tools: []BuiltinToolSelection{{ConnectorID: "fs"}}},
				}}
			},
			wantErr: "only the executor runs tools",
		},
		{
			name: "planexecute replanner must not set max_iterations",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute, PlanExecute: &BuiltinPlanExecute{
					Replanner: &BuiltinPlanExecuteRole{MaxIterations: 3},
				}}
			},
			wantErr: "executor-only",
		},
		{
			name: "planexecute executor tool service must be bound",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute, PlanExecute: &BuiltinPlanExecute{
					Executor: &BuiltinPlanExecuteRole{Tools: []BuiltinToolSelection{{ConnectorID: "unbound-svc"}}},
				}}
			},
			wantErr: "must appear in resources.connector_ids",
		},
		{
			name: "factory is exclusive to custom topologies",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindDeep, Factory: "unused"}
			},
			wantErr: "only meaningful for kind custom",
		},
		{
			name: "custom requires a registered factory",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindCustom, Factory: "not-linked"}
			},
			wantErr: "not registered in this build",
		},
		{
			name: "custom topology is root-only",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindSequential, SubAgents: []BuiltinSubAgent{
					{Name: "child", Topology: &BuiltinTopology{Kind: TopologyKindCustom, Factory: "any"}},
				}}
			},
			wantErr: "only supported on the root topology",
		},
		{
			name: "duplicate sub agent names",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindSequential, SubAgents: []BuiltinSubAgent{{Name: "dup"}, {Name: "dup"}}}
			},
			wantErr: "duplicated",
		},
		{
			name: "agentsmd enabled requires docs",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{AgentsMD: &BuiltinAgentsMD{Enabled: true}}
			},
			wantErr: "requires at least one doc",
		},
		{
			name: "agentsmd docs require a path",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{AgentsMD: &BuiltinAgentsMD{
					Enabled: true,
					Docs:    []BuiltinAgentsMDDoc{{Path: "", Content: "rules"}},
				}}
			},
			wantErr: "docs require a path",
		},
		{
			name: "agentsmd doc paths must be unique",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{AgentsMD: &BuiltinAgentsMD{
					Enabled: true,
					Docs: []BuiltinAgentsMDDoc{
						{Path: "AGENTS.md", Content: "one"},
						{Path: "AGENTS.md", Content: "two"},
					},
				}}
			},
			wantErr: "duplicated",
		},
		{
			name: "agentsmd docs require content",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{AgentsMD: &BuiltinAgentsMD{
					Enabled: true,
					Docs:    []BuiltinAgentsMDDoc{{Path: "AGENTS.md", Content: "  \n"}},
				}}
			},
			wantErr: "requires content",
		},
		{
			name: "agentsmd docs are capped in total size",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{AgentsMD: &BuiltinAgentsMD{
					Enabled: true,
					Docs:    []BuiltinAgentsMDDoc{{Path: "AGENTS.md", Content: strings.Repeat("x", maxBuiltinInlineContentBytes+1)}},
				}}
			},
			wantErr: "total content limit",
		},
		{
			name: "reduction thresholds must be non-negative",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{Reduction: &BuiltinReduction{Enabled: true, MaxTokensForClear: -1}}
			},
			wantErr: "max_tokens_for_clear must be non-negative",
		},
		{
			name: "skill enabled requires skills",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{Skill: &BuiltinSkill{Enabled: true}}
			},
			wantErr: "requires at least one skill",
		},
		{
			name: "skills require a name",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{Skill: &BuiltinSkill{
					Enabled: true,
					Skills:  []BuiltinSkillDoc{{Name: "  ", Content: "steps"}},
				}}
			},
			wantErr: "skills require a name",
		},
		{
			name: "skill names must be unique",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{Skill: &BuiltinSkill{
					Enabled: true,
					Skills:  []BuiltinSkillDoc{{Name: "pdf", Content: "one"}, {Name: "pdf", Content: "two"}},
				}}
			},
			wantErr: "duplicated",
		},
		{
			name: "skills require content",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{Skill: &BuiltinSkill{
					Enabled: true,
					Skills:  []BuiltinSkillDoc{{Name: "pdf", Content: " \n"}},
				}}
			},
			wantErr: "requires content",
		},
		{
			name: "toolsearch requires declared tools",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Tools = nil
				a.Resources.ConnectorIDs = nil
				a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{ToolSearch: &BuiltinToolSearch{Enabled: true}}
			},
			wantErr: "toolsearch requires the definition to declare tools",
		},
		{
			name: "model retry bounds",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Model.Retry = &BuiltinModelRetry{MaxRetries: 6}
			},
			wantErr: "retry.max_retries must be between 1 and 5",
		},
		{
			name: "model retry rejects zero",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Model.Retry = &BuiltinModelRetry{}
			},
			wantErr: "retry.max_retries must be between 1 and 5",
		},
		{
			name: "planexecute root model must not carry retry",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Model.Retry = &BuiltinModelRetry{MaxRetries: 2}
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute}
			},
			wantErr: "model.retry is not supported when topology.kind is planexecute",
		},
		{
			name: "planexecute role model must not carry retry",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute, PlanExecute: &BuiltinPlanExecute{
					Planner: &BuiltinPlanExecuteRole{Model: &BuiltinModel{LLMRouteID: "chat-main", Retry: &BuiltinModelRetry{MaxRetries: 2}}},
				}}
			},
			wantErr: "model.retry is not supported for planexecute roles",
		},
		{
			name: "planexecute sub-agent model must not carry retry",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindSequential, SubAgents: []BuiltinSubAgent{{
					Name:     "planner",
					Model:    &BuiltinModel{LLMRouteID: "chat-main", Retry: &BuiltinModelRetry{MaxRetries: 2}},
					Topology: &BuiltinTopology{Kind: TopologyKindPlanExecute},
				}}}
			},
			wantErr: "model.retry is not supported when topology.kind is planexecute",
		},
		{
			name: "permissions mode must be a known value",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Permissions = &BuiltinPermissions{Mode: "ask"}
			},
			wantErr: "permissions.mode must be",
		},
		{
			name: "permissions values must be non-negative",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Permissions = &BuiltinPermissions{Mode: PermissionModeInteractive, TimeoutSeconds: -1}
			},
			wantErr: "permissions values must be non-negative",
		},
		{
			name: "auto_approve_tools requires interactive mode",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Permissions = &BuiltinPermissions{AutoApproveTools: []string{"fs/read_file"}}
			},
			wantErr: "auto_approve_tools requires mode",
		},
		{
			name: "auto_approve_tools entries must be fully qualified",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Permissions = &BuiltinPermissions{Mode: PermissionModeInteractive, AutoApproveTools: []string{"read_file"}}
			},
			wantErr: "must be <connector_id>/<tool_name>",
		},
		{
			name: "auto_approve_tools entries must resolve to declared tools",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Permissions = &BuiltinPermissions{Mode: PermissionModeInteractive, AutoApproveTools: []string{"fs/write_file"}}
			},
			wantErr: "does not resolve to a declared tool",
		},
		{
			name: "auto_approve_tools entries must be unique",
			mutate: func(a *Agent) {
				a.Runtime.Builtin.Permissions = &BuiltinPermissions{Mode: PermissionModeInteractive, AutoApproveTools: []string{"fs/read_file", "fs/read_file"}}
			},
			wantErr: "is duplicated",
		},
		{
			name: "acp runtime must not carry a builtin block",
			mutate: func(a *Agent) {
				a.Runtime.Type = RuntimeTypeACP
				a.Runtime.ACP = &ACPRuntime{}
			},
			wantErr: "runtime.builtin must be empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validBuiltinAgent()
			tc.mutate(&a)
			err := a.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestBuiltinPlanExecuteAndDeepValidate(t *testing.T) {
	pe := validBuiltinAgent()
	pe.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute, MaxIterations: 5, PlanExecute: &BuiltinPlanExecute{
		Planner:  &BuiltinPlanExecuteRole{Model: &BuiltinModel{LLMRouteID: "chat-main", Model: "planner"}},
		Executor: &BuiltinPlanExecuteRole{Tools: []BuiltinToolSelection{{ConnectorID: "fs"}}, MaxIterations: 8},
	}}
	pe.Normalize()
	if err := pe.Validate(); err != nil {
		t.Fatalf("Validate() planexecute error = %v, want nil", err)
	}

	deep := validBuiltinAgent()
	deep.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindDeep}
	deep.Normalize()
	if err := deep.Validate(); err != nil {
		t.Fatalf("Validate() deep without sub_agents error = %v, want nil", err)
	}
	deep.Runtime.Builtin.Topology.SubAgents = []BuiltinSubAgent{{Name: "researcher", Description: "digs into details"}}
	if err := deep.Validate(); err != nil {
		t.Fatalf("Validate() deep with sub_agents error = %v, want nil", err)
	}
}

func TestBuiltinMiddlewaresValidateAndNormalize(t *testing.T) {
	a := validBuiltinAgent()
	a.Runtime.Builtin.Middlewares = &BuiltinMiddlewares{
		Summarization: &BuiltinSummarization{Enabled: true, TriggerTokens: 4096},
		AgentsMD: &BuiltinAgentsMD{
			Enabled: true,
			Docs: []BuiltinAgentsMDDoc{
				{Path: " ./AGENTS.md ", Content: "Root rules.\n@style/go.md"},
				{Path: "style//go.md", Content: "Go style rules."},
			},
		},
		Reduction: &BuiltinReduction{Enabled: true, MaxTokensForClear: 120000, ClearExcludeTools: []string{" read_file ", ""}},
	}
	a.Normalize()
	if err := a.Validate(); err != nil {
		t.Fatalf("Validate() error = %v, want nil", err)
	}
	docs := a.Runtime.Builtin.Middlewares.AgentsMD.Docs
	if docs[0].Path != "AGENTS.md" || docs[1].Path != "style/go.md" {
		t.Fatalf("doc paths = %q/%q, want cleaned AGENTS.md and style/go.md", docs[0].Path, docs[1].Path)
	}
	if got := a.Runtime.Builtin.Middlewares.Reduction.ClearExcludeTools; len(got) != 1 || got[0] != "read_file" {
		t.Fatalf("clear_exclude_tools = %v, want [read_file]", got)
	}
}

func TestBuiltinCustomFactoryNameRegistryUnblocksValidation(t *testing.T) {
	RegisterBuiltinFactoryName("linked-factory")
	a := validBuiltinAgent()
	a.Runtime.Builtin.Topology = BuiltinTopology{Kind: TopologyKindCustom, Factory: "linked-factory"}
	if err := a.Validate(); err != nil {
		t.Fatalf("Validate() error = %v, want registered factory to pass", err)
	}
}

func TestBuiltinNormalizeClearsOtherRuntimesAndDefaultsTopology(t *testing.T) {
	a := validBuiltinAgent()
	a.Runtime.ACP = &ACPRuntime{}
	a.Runtime.HTTP = &HTTPRuntime{CardURL: "http://localhost/.well-known/agent-card.json", Protocol: "a2a"}
	a.Runtime.Builtin.Topology.Kind = ""
	a.Normalize()
	if a.Runtime.ACP != nil || a.Runtime.HTTP != nil {
		t.Fatal("Normalize() must clear non-builtin runtime blocks")
	}
	if a.Runtime.Builtin.Topology.Kind != TopologyKindSingle {
		t.Fatalf("topology kind = %q, want default single", a.Runtime.Builtin.Topology.Kind)
	}
}

func TestBuiltinRejectsIgnoredNodeOptionsAndInheritedRetry(t *testing.T) {
	for _, kind := range []string{TopologyKindLoop, TopologyKindSequential, TopologyKindParallel} {
		a := validBuiltinAgent()
		b := a.Runtime.Builtin
		b.Topology = BuiltinTopology{Kind: kind, SubAgents: []BuiltinSubAgent{{Name: "leaf"}}}
		if err := a.Validate(); err == nil || !strings.Contains(err.Error(), "tools") {
			t.Fatalf("%s tools: %v", kind, err)
		}
		b.Tools = nil
		b.Middlewares = &BuiltinMiddlewares{PlanTask: &BuiltinPlanTask{Enabled: true}}
		if err := a.Validate(); err == nil || !strings.Contains(err.Error(), "middlewares") {
			t.Fatalf("%s middleware: %v", kind, err)
		}
		b.Middlewares = nil
		b.Model.Retry = &BuiltinModelRetry{MaxRetries: 2}
		b.Topology.SubAgents[0].Topology = &BuiltinTopology{Kind: TopologyKindPlanExecute}
		if err := a.Validate(); err == nil || !strings.Contains(err.Error(), "retry") {
			t.Fatalf("%s inherited retry: %v", kind, err)
		}
		b.Topology.SubAgents[0].Model = &BuiltinModel{LLMRouteID: "chat-main"}
		if err := a.Validate(); err != nil {
			t.Fatalf("%s explicit role override: %v", kind, err)
		}
	}
}

func TestBuiltinNestedModelOverrideRequiresRoute(t *testing.T) {
	for _, m := range []*BuiltinModel{nil, {}, {Model: "other"}, {Retry: &BuiltinModelRetry{MaxRetries: 1}}, {LLMRouteID: "chat-main", Model: "other"}} {
		a := validBuiltinAgent()
		b := a.Runtime.Builtin
		b.Topology = BuiltinTopology{Kind: TopologyKindSupervisor, SubAgents: []BuiltinSubAgent{{Name: "child", Model: m}}}
		wantErr := m != nil && m.LLMRouteID == "" && (m.Model != "" || m.Retry != nil)
		if err := a.Validate(); (err != nil) != wantErr || err != nil && !strings.Contains(err.Error(), "llm_route_id") {
			t.Errorf("child model %+v: %v", m, err)
		}
		b.Topology = BuiltinTopology{Kind: TopologyKindPlanExecute, PlanExecute: &BuiltinPlanExecute{Executor: &BuiltinPlanExecuteRole{Model: m}}}
		if err := a.Validate(); (err != nil) != wantErr || err != nil && !strings.Contains(err.Error(), "llm_route_id") {
			t.Errorf("executor model %+v: %v", m, err)
		}
	}
}

func TestBuiltinTopologyDepthIncludesImplicitSingle(t *testing.T) {
	a := validBuiltinAgent()
	node := &a.Runtime.Builtin.Topology
	for depth := 1; depth <= maxBuiltinTopologyDepth; depth++ {
		*node = BuiltinTopology{Kind: TopologyKindSupervisor, SubAgents: []BuiltinSubAgent{{Name: "child"}}}
		if err := a.Validate(); (err != nil) != (depth == maxBuiltinTopologyDepth) {
			t.Fatalf("implicit leaf at depth %d: %v", depth+1, err)
		}
		node.SubAgents[0].Topology = &BuiltinTopology{Kind: TopologyKindSingle}
		if err := a.Validate(); (err != nil) != (depth == maxBuiltinTopologyDepth) {
			t.Fatalf("explicit leaf at depth %d: %v", depth+1, err)
		}
		node = node.SubAgents[0].Topology
	}
}

func TestBuiltinTimeoutBounds(t *testing.T) {
	a := validBuiltinAgent()
	limit := int64(9223372036) // last whole second representable in time.Duration
	if int64(int(limit+1)) != limit+1 {
		t.Skip("timeout fields are narrower than time.Duration seconds")
	}
	b := a.Runtime.Builtin
	b.Limits = &BuiltinLimits{TurnTimeoutSeconds: int(limit)}
	b.Permissions = &BuiltinPermissions{Mode: PermissionModeInteractive, TimeoutSeconds: int(limit)}
	a.Normalize()
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	b.Limits.TurnTimeoutSeconds++
	if err := a.Validate(); err == nil || !strings.Contains(err.Error(), "turn_timeout_seconds") {
		t.Errorf("turn deadline overflow: %v", err)
	}
	b.Limits.TurnTimeoutSeconds = 0
	b.Permissions.TimeoutSeconds++
	if err := a.Validate(); err == nil || !strings.Contains(err.Error(), "permissions.timeout_seconds") {
		t.Errorf("approval TTL overflow: %v", err)
	}
}

func TestStoredAgentRejectsRepeatedBuiltinEnvelopes(t *testing.T) {
	const prefix = `{"id":"a","name":"a","routes":{"llm_route_ids":["r"]},`
	const manual = `{"model":{"llm_route_id":"r"},"permissions":{"mode":"interactive"}}`
	const implicit = `{"model":{"llm_route_id":"r"}}`
	for _, fields := range []string{
		`"runtime":{"type":"builtin","builtin":` + manual + `,"Builtin":` + implicit + `}`,
		`"runtime":{"type":"builtin","builtin":` + manual + `},"Runtime":{"type":"builtin","builtin":` + implicit + `}`,
		`"runtime":{"type":"builtin","builtin":` + manual + `,"builtin":` + implicit + `}`,
	} {
		if _, err := DecodeStoredAgentConfig([]byte(prefix + fields + "}")); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("expected duplicate rejection for %s, got %v", fields, err)
		}
	}
}
