// Package agent is the external control-plane layer that composes the gateway's
// LLM, MCP, ACP, and metrics surfaces around an operator-facing agent identity.
//
// It depends on the lower-level protocol managers and query services; the
// protocol packages must not depend on pkg/agent. See
// docs/design/agents-control-plane.md for the full direction.
package agent

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/agent-guide/agent-gateway/internal/strictjson"
	"github.com/agent-guide/agent-gateway/pkg/acp"
	acplauncher "github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	acpsession "github.com/agent-guide/agent-gateway/pkg/acp/session"
)

var (
	ErrAgentNotConfigured = fmt.Errorf("agent is not configured")
	ErrAgentRouteTarget   = fmt.Errorf("agent is targeted by an agent route")
	ErrLLMRouteReferenced = fmt.Errorf("llm route is referenced by agents")
	ErrMCPRouteReferenced = fmt.Errorf("mcp route is referenced by agents")
)

// Runtime backend types, split by who owns the agent's process lifecycle.
const (
	// RuntimeTypeACP: the gateway owns the lifecycle (process pool, sessions,
	// permission flow, transcript) for the Agent.
	RuntimeTypeACP = "acp"
	// RuntimeTypeHTTP: the agent service owns its own lifecycle; the gateway is
	// a client and dispatches common turns through the Path B A2A adapter.
	RuntimeTypeHTTP = "http"
	// RuntimeTypeBuiltin: no separate process at all — the agent is a persisted
	// definition materialized by the in-process generic ADK host
	// (docs/design/agents-control-plane.md §5.7).
	RuntimeTypeBuiltin = "builtin"
)

// Agent is a first-class management object representing an operator-facing agent
// identity, not a protocol-specific service.
type Agent struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Runtime     Runtime   `json:"runtime"`
	Routes      Routes    `json:"routes"`
	Resources   Resources `json:"resources"`
	Policy      Policy    `json:"policy"`
	Disabled    bool      `json:"disabled"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Runtime is authoritative for execution. It binds the agent to exactly one
// runtime backend instance, selected by Type.
type Runtime struct {
	Type    string          `json:"type"`
	ACP     *ACPRuntime     `json:"acp,omitempty"`
	HTTP    *HTTPRuntime    `json:"http,omitempty"`
	Builtin *BuiltinRuntime `json:"builtin,omitempty"`
}

// ACPRuntime is the Agent-owned ACP execution configuration. Agent identity,
// lifecycle metadata, and disabled state stay on Agent itself.
// CWD supplies the default working directory. The selected launcher defines
// any adapter-specific flag used to pass the effective directory.
type ACPRuntime struct {
	Launcher        string            `json:"launcher"`
	Args            []string          `json:"args,omitempty"`
	CWD             string            `json:"cwd"`
	AllowedRoots    []string          `json:"allowed_roots,omitempty"`
	DefaultModel    string            `json:"default_model,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	ConfigOverrides map[string]string `json:"config_overrides,omitempty"`
	IdleTTL         *time.Duration    `json:"idle_ttl,omitempty"`
	MaxInstances    int               `json:"max_instances,omitempty"`
	PermissionMode  string            `json:"permission_mode,omitempty"`
}

// HTTPRuntime identifies a remote Agent Card and the policy used to execute it.
type HTTPRuntime struct {
	CardURL        string `json:"card_url"`
	Protocol       string `json:"protocol"`
	AuthRef        string `json:"auth_ref,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// Routes are resource references; they do not select the execution backend.
// LLM routes are shared dependencies, not Agent ownership or authorization.
// MCP routes retain exclusive ownership for legacy attribution.
type Routes struct {
	LLMRouteIDs []string `json:"llm_route_ids,omitempty"`
	MCPRouteIDs []string `json:"mcp_route_ids,omitempty"`
}

// Resources declares management relationships. ConnectorIDs also validates
// builtin tool definitions; it is not a cross-runtime authorization mechanism.
type Resources struct {
	ProviderIDs   []string `json:"provider_ids,omitempty"`
	ConnectorIDs  []string `json:"connector_ids,omitempty"`
	VirtualKeyIDs []string `json:"virtual_key_ids,omitempty"`
}

// Policy holds runtime-agnostic governance only. Runtime-specific config
// belongs under runtime.<type>.
type Policy struct {
	MaxAgentDepth int `json:"max_agent_depth,omitempty"`
	// Budget is retained to explicitly reject unsupported configuration,
	// including an empty object, rather than silently implying enforcement.
	Budget *Budget `json:"budget,omitempty"`
}

type Budget struct {
	MaxTurnsPerDay  int `json:"max_turns_per_day,omitempty"`
	MaxTokensPerDay int `json:"max_tokens_per_day,omitempty"`
}

// DecodeDefinition applies the same closed schema as the Bundle to writes
// and stored records. Keep this separate from Agent, which is also embedded
// in Admin response views with additional fields.
func DecodeDefinition(data []byte) (Agent, error) {
	var a *Agent
	if err := strictjson.DecodeEnvelope(data, &a, len(data), 64); err != nil {
		return Agent{}, err
	}
	if a == nil {
		return Agent{}, fmt.Errorf("agent definition must be an object")
	}
	return *a, nil
}

func DecodeStoredAgentConfig(data []byte) (any, error) {
	a, err := DecodeDefinition(data)
	if err != nil {
		// The store codec receives only the payload. Read the ID separately
		// for diagnostics when a malformed field prevented a full decode.
		var identity struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(data, &identity) != nil || identity.ID == "" {
			identity.ID = "<unknown>"
		}
		return nil, fmt.Errorf("decode stored agent %q: %w; inspect with scripts/repair-architecture-config", identity.ID, err)
	}
	a.Normalize()
	if err := a.Validate(); err != nil {
		return nil, err
	}
	return &a, nil
}

func (a *Agent) Normalize() {
	if a == nil {
		return
	}
	a.ID = strings.TrimSpace(a.ID)
	a.Name = strings.TrimSpace(a.Name)
	a.Description = strings.TrimSpace(a.Description)
	a.Runtime.Type = strings.TrimSpace(a.Runtime.Type)
	switch a.Runtime.Type {
	case RuntimeTypeACP:
		if a.Runtime.ACP != nil {
			a.Runtime.ACP.normalize()
		}
		a.Runtime.HTTP = nil
		a.Runtime.Builtin = nil
	case RuntimeTypeHTTP:
		if a.Runtime.HTTP != nil {
			a.Runtime.HTTP.CardURL = strings.TrimSpace(a.Runtime.HTTP.CardURL)
			a.Runtime.HTTP.Protocol = strings.ToLower(strings.TrimSpace(a.Runtime.HTTP.Protocol))
			a.Runtime.HTTP.AuthRef = strings.TrimSpace(a.Runtime.HTTP.AuthRef)
		}
		a.Runtime.ACP = nil
		a.Runtime.Builtin = nil
	case RuntimeTypeBuiltin:
		a.Runtime.Builtin.normalize()
		a.Runtime.ACP = nil
		a.Runtime.HTTP = nil
	}
	a.Routes.LLMRouteIDs = normalizeIDs(a.Routes.LLMRouteIDs)
	a.Routes.MCPRouteIDs = normalizeIDs(a.Routes.MCPRouteIDs)
	a.Resources.ProviderIDs = normalizeIDs(a.Resources.ProviderIDs)
	a.Resources.ConnectorIDs = normalizeIDs(a.Resources.ConnectorIDs)
	a.Resources.VirtualKeyIDs = normalizeIDs(a.Resources.VirtualKeyIDs)
}

func (a Agent) Validate() error {
	if a.ID == "" {
		return fmt.Errorf("id is required")
	}
	if a.Name == "" {
		return fmt.Errorf("name is required")
	}
	switch a.Runtime.Type {
	case RuntimeTypeACP:
		if a.Runtime.ACP == nil {
			return fmt.Errorf("runtime.acp is required for acp runtime")
		}
		if a.Runtime.HTTP != nil {
			return fmt.Errorf("runtime.http must be empty for acp runtime")
		}
		if a.Runtime.Builtin != nil {
			return fmt.Errorf("runtime.builtin must be empty for acp runtime")
		}
		if err := a.Runtime.ACP.validate(); err != nil {
			return fmt.Errorf("runtime.acp: %w", err)
		}
	case RuntimeTypeHTTP:
		if a.Runtime.HTTP == nil {
			return fmt.Errorf("runtime.http is required for http runtime")
		}
		if err := a.Runtime.HTTP.validate(); err != nil {
			return fmt.Errorf("runtime.http: %w", err)
		}
		if a.Runtime.ACP != nil {
			return fmt.Errorf("runtime.acp must be empty for http runtime")
		}
		if a.Runtime.Builtin != nil {
			return fmt.Errorf("runtime.builtin must be empty for http runtime")
		}
	case RuntimeTypeBuiltin:
		if a.Runtime.ACP != nil {
			return fmt.Errorf("runtime.acp must be empty for builtin runtime")
		}
		if a.Runtime.HTTP != nil {
			return fmt.Errorf("runtime.http must be empty for builtin runtime")
		}
		if err := a.validateBuiltin(); err != nil {
			return err
		}
	case "":
		return fmt.Errorf("runtime.type is required")
	default:
		return fmt.Errorf("unsupported runtime.type %q", a.Runtime.Type)
	}
	if a.Policy.MaxAgentDepth < 0 {
		return fmt.Errorf("policy.max_agent_depth must be non-negative")
	}
	if a.Policy.Budget != nil {
		return fmt.Errorf("agent %q policy.budget is unsupported: budgets are not enforced; explicitly remove the field with scripts/repair-architecture-config (docs/guides/architecture-config-recovery.md)", a.ID)
	}
	return nil
}

func (c HTTPRuntime) validate() error {
	if c.CardURL == "" {
		return fmt.Errorf("card_url is required")
	}
	u, err := url.Parse(c.CardURL)
	if err != nil || !u.IsAbs() || u.Host == "" {
		return fmt.Errorf("card_url must be an absolute HTTP(S) URL")
	}
	if u.User != nil || u.Fragment != "" {
		return fmt.Errorf("card_url must not contain userinfo or a fragment")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		host := strings.TrimSpace(u.Hostname())
		ip := net.ParseIP(host)
		if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("card_url must use HTTPS except for loopback HTTP")
		}
	default:
		return fmt.Errorf("card_url must use HTTP or HTTPS")
	}
	if c.Protocol != "a2a" {
		return fmt.Errorf("protocol must be %q", "a2a")
	}
	if c.TimeoutSeconds < 0 {
		return fmt.Errorf("timeout_seconds must be non-negative")
	}
	return nil
}

func (c *ACPRuntime) normalize() {
	if c == nil {
		return
	}
	cfg := c.commonHostConfig()
	cfg.Normalize()
	c.Launcher, c.CWD, c.AllowedRoots = cfg.Launcher, cfg.CWD, cfg.AllowedRoots
	c.DefaultModel, c.Env, c.ConfigOverrides = cfg.DefaultModel, cfg.Env, cfg.ConfigOverrides
	c.PermissionMode = cfg.PermissionMode
}

func (c *ACPRuntime) UnmarshalJSON(data []byte) error {
	type plain ACPRuntime
	var cfg plain
	if err := strictjson.DecodeEnvelope(data, &cfg, 4<<20, 64); err != nil {
		return fmt.Errorf("runtime.acp: %w (use scripts/repair-architecture-config for old stored Agent configurations)", err)
	}
	*c = ACPRuntime(cfg)
	return nil
}

func (c ACPRuntime) validate() error {
	if err := acplauncher.ValidateArgs(c.Args); err != nil {
		return err
	}
	return c.commonHostConfig().ValidateDefinition()
}

// withPoolDefaults resolves inherited settings on a copy for both process
// fingerprints and trusted client bindings. Leave explicit idle_ttl zero intact.
func (c ACPRuntime) withPoolDefaults(pool acp.PoolConfig) ACPRuntime {
	pool = pool.WithDefaults()
	if c.IdleTTL == nil {
		c.IdleTTL = &pool.DefaultIdleTTL
	}
	if c.MaxInstances == 0 {
		c.MaxInstances = pool.DefaultMaxInstances
	}
	return c
}

// HostConfig resolves pool defaults, the deployment launcher and the Agent's
// arguments without materializing inherited settings on the stored Agent.
func (c ACPRuntime) HostConfig(launchers acplauncher.Launchers, pool acp.PoolConfig) (acpsession.Config, error) {
	cfg := c.withPoolDefaults(pool).commonHostConfig()
	cfg.Normalize()
	cfg, err := cfg.ResolveLauncher(launchers)
	if err != nil {
		return acpsession.Config{}, err
	}
	cfg.Args = append(cfg.Args, c.Args...)
	return cfg, nil
}

func (c ACPRuntime) commonHostConfig() acpsession.Config {
	cfg := acpsession.Config{
		Launcher:        c.Launcher,
		CWD:             c.CWD,
		AllowedRoots:    c.AllowedRoots,
		DefaultModel:    c.DefaultModel,
		Env:             c.Env,
		ConfigOverrides: c.ConfigOverrides,
		MaxInstances:    c.MaxInstances,
		PermissionMode:  c.PermissionMode,
	}
	if c.IdleTTL != nil {
		cfg.IdleTTL = *c.IdleTTL
	}
	return cfg.Clone()
}

func (a *Agent) NormalizeTimestamps(now time.Time) {
	if a == nil {
		return
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	a.UpdatedAt = now
}

func normalizeIDs(ids []string) []string {
	if len(ids) == 0 {
		return ids
	}
	out := make([]string, 0, len(ids))
	seen := map[string]struct{}{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (r *Runtime) UnmarshalJSON(data []byte) error {
	type plain Runtime
	var p plain
	if err := strictjson.DecodeEnvelope(data, &p, 4<<20, 64); err != nil {
		return err
	}
	*r = Runtime(p)
	return nil
}

func (c *HTTPRuntime) UnmarshalJSON(data []byte) error {
	type plain HTTPRuntime
	var p plain
	if err := strictjson.DecodeStruct(data, &p, 4<<20, 64); err != nil {
		return err
	}
	*c = HTTPRuntime(p)
	return nil
}

func (r *Routes) UnmarshalJSON(data []byte) error {
	type plain Routes
	var p plain
	if err := strictjson.DecodeStruct(data, &p, 4<<20, 64); err != nil {
		return err
	}
	*r = Routes(p)
	return nil
}

func (p *Policy) UnmarshalJSON(data []byte) error {
	type plain Policy
	var v plain
	if err := strictjson.DecodeStruct(data, &v, 4<<20, 64); err != nil {
		return err
	}
	*p = Policy(v)
	return nil
}

func (r *Resources) UnmarshalJSON(data []byte) error {
	type plain Resources
	var p plain
	if err := strictjson.DecodeStruct(data, &p, 4<<20, 64); err != nil {
		return err
	}
	*r = Resources(p)
	return nil
}
