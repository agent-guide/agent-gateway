# pkg/agent — AGENTS.md

Scope: the agent control plane under `pkg/agent/`, excluding the builtin host's
implementation details. Paths are repository-root relative; the root
`AGENTS.md` global rules apply. For `pkg/agent/builtin/`, also read its nested
`AGENTS.md`.

## Control plane

The external control-plane layer that composes the LLM/MCP/ACP/metrics surfaces
around an operator-facing agent identity. It depends on the lower protocol
managers; those packages must not depend on `pkg/agent`.

Important files:

Agent validation rejects every non-null `policy.budget`, including empty/all-zero
objects, because there is no budget executor. Stored loading and Refresh must
apply the same rule before publication; failures identify the Agent and offline
recovery entry point. Never silently remove old budgets. Resources are management
declarations; ConnectorIDs are strong Connector dependencies and validate
builtin tool definitions. They block Connector deletion even for disabled Agents.
Remove declarations/selections explicitly before deleting a Connector. ProviderIDs and VirtualKeyIDs are not per-request authorization.
Agent `policy.max_agent_depth` remains a builtin-host check; the independent
process metrics limit checks incoming `X-Agent-Depth` in the dispatcher. Do not
merge them or extend the Agent policy to other runtimes in this refactoring.

- `execution/`: the runtime-neutral, turn-first Agent execution contracts,
  optional capability interfaces, normalized errors, and backend registry.
  It may depend on the `Agent` definition but must not import ACP, LLM, MCP, or
  other runtime implementations; adapters in `pkg/agent/runtimebackend` sit above
  both sides.
  `AgentGateway` registers the shipping ACP and builtin adapters during
  bootstrap. Public ACP/builtin turns enter through Agent Turn Protocol
  (`protocol: at`) routes and share the run sequencer and identity bridge.
  AT enforces the 4 MiB request limit before turn and permission decoding.
  Preserve session and resume IDs from the backend session event on
  synthesized terminals. Keep explicit new approval IDs intact.
  Only cursor-owning backends persist a continuation on permission_required.
  An active-stream permission followed by that stop reason still ends in done.
  The gateway-owned run registry and permission broker provide exact-run
  cancellation, bounded terminal tombstones, and one-shot opaque continuation
  claims. Claimed permission ids retain short-lived owner/runtime routing
  metadata so concurrent Agent entry points keep converging on the
  broker after the winner removes continuation state. Agent Admin
  capability/run/permission/session/transcript reads must
  resolve through these interfaces and fail with the normalized capability
  error when unsupported. Keep the optional session `cwd` for ACP callers.
  Builtin Admin permission decisions are two-phase:
  the response advertises `resume_required`, and the decided continuation
  retains the original permission expiry until the next turn consumes it.
  The common broker owns expiry scheduling and shutdown drain; backend stores
  never run independent expiry sweeps. Public pending-permission records expose
  only allowlisted action identity/display and ACP option identity/kind/display
  fields, never native payloads or tool arguments. Opaque continuation tokens
  are resolved only in backend-owned stores.
  Durable business workflows are owned by an upper-layer workbench and
  external engine; their Workers use AgentRoute. `pkg/agent/execution` must not grow a
  gateway AgentTask state machine or import a Temporal SDK.
- `runtimebackend/`: concrete ACP, builtin and HTTP execution adapters, the
  shared HTTP runtime manager, and backend assembly/lifecycle. It depends on
  `execution/` and lower runtimes, never `pkg/gateway`. Gateway injects shared
  controls and owns application bootstrap/shutdown. Read its nested `AGENTS.md`.
- `types.go`: the `Agent` model. Runtime is `acp` (gateway owns the lifecycle and
  stores execution config inline under `runtime.acp`), `http` (the agent owns
  its own lifecycle), or `builtin` (no separate process — a persisted
  definition materialized by the in-process ADK host). LLM and MCP are
  `resources`, not runtime types. `policy` is runtime-agnostic; ACP operational
  config stays under `Agent.runtime.acp`. The Agent projects common settings
  and the resolved deployment launcher into `session.Config`. Optional
  `runtime.acp.args` are appended to the launcher arguments. `runtime.acp.cwd`
  sets the Agent's default working directory. The adapter's optional cwd flag
  name comes from the launcher. Manager writes,
  stored loading and recovery validate the arguments and launcher reference
  before publication. Launcher writes share `WithDefinitionSnapshot` with
  Agent mutations and publish ACP state from the locked definition snapshot.
  Preserve the distinction between omitted `runtime.acp.idle_ttl` (inherit)
  and explicit zero (disable idle expiry) across storage and Bundle export.
  Resolve host defaults only for execution. Zero `max_instances` inherits.
  Use `DecodeDefinition` for complete Agent writes and stored records.
  Reject unknown and repeated fields at the root and in nested structs even
  when their case differs. Keep Admin response views independently decodable.
  Preserve case-sensitive keys in `env` and `config_overrides`.
  HTTP execution is governed by
  `docs/design/http-agent-runtime.md`: A2A Protocol 1.0 JSON-RPC is the first
  southbound dialect; `HTTPRuntime` uses `card_url` plus required `protocol`
  and optional `timeout_seconds`; the obsolete design-only `endpoint` field is
  not accepted. The
  selected Card interface owns the service URL and tenant. Path B dispatches
  HTTP Agents through the Agent Turn Protocol `/turn` contract using the `HTTPBackend` in
  `pkg/agent/runtimebackend`; native Path A proxy ingress executes through `protocol=a2a`
  AgentRoutes. A2A wire types and the JSON-RPC client/proxy live in
  `pkg/a2a`; this package must not import it. HTTP `auth_ref` points to an
  existing credential with exact non-provider scope `http-agent:<agent_id>`;
  Agent definitions and runtime snapshots never contain
  the resolved secret. The fixed HTTP transport limits are gateway policy, not
  additional Agent schema fields.
- `builtin_types.go`: the `runtime.builtin` definition schema — model resolved
  through an LLM route (must appear in `routes.llm_route_ids`) with an
  optional `retry` block (`max_retries` 1–5, node-level ADK retry over the
  route's own candidate fallback; 429/5xx only; rejected on planexecute
  roles, which expose no retry seam), tools referencing
  MCP services (must appear in `resources.connector_ids`), topology kinds
  `single`/`sequential`/`parallel`/`loop`/`supervisor`/`planexecute`/`deep`/
  `custom` (`planexecute` configures roles through the optional
  `topology.plan_execute` block — `planner`/`executor`/`replanner` inherit the
  node's model unless overridden, and only the executor carries tools; `deep`
  reuses the node's own fields with optional `sub_agents`; `custom`
  requires a factory name registered in the linked binary and is root-only —
  a factory receives the whole `BuiltinRuntime` definition, so a nested custom
  node is rejected at validation and again at materialization), inline-only
  sub-agent definitions, middleware toggles (`summarization`; `agentsmd` over
  inline virtual docs — never host filesystem paths; clear-only `reduction`
  with no truncation/offload phase; `toolsearch` gating the node's MCP tools
  behind a `tool_search` meta-tool, requiring declared tools; `plantask`
  task tools over a session-scoped in-memory board; `skill` over inline
  virtual skills, inline execution only — no fork/model frontmatter;
  defensive `patchtoolcalls` completing dangling tool exchanges),
  root-level `permissions` (HITL tool gating,
  `docs/design/builtin-agent-runtime.md` §9: mode
  `auto_approve`/`interactive`, `timeout_seconds`, `max_pending`, and
  fully-qualified `auto_approve_tools` validated against tools declared
  anywhere in the topology), and fail-closed `limits`
  (`max_concurrent_turns`, `turn_timeout_seconds`).
- Reject builtin turn and approval timeouts that overflow time.Duration.
- Validate effective inherited models before publication. Reject planexecute
  retry, tools on non-executing workflow parents, and enabled middleware on
  sequential, loop, parallel and planexecute roots. Plain loop defaults to
  10 rounds. Count the root and implicit single leaves in the four-level
  limit. Empty child and role models inherit the complete parent model.
  Nonempty overrides require llm_route_id. Keep offline replacement validation aligned.
- Decode the complete `runtime.builtin` object strictly, including nested
  policies. Count case variants of a field as duplicates, including the
  enclosing `runtime` and `builtin` fields. Keep offline
  repair available for malformed stored definitions.
- Preserve blank Connector tool names through normalization so validation
  rejects them at every node. An empty list selects the entire catalog.
- `ClientScope` binds trusted route, issued VirtualKey, Agent and runtime.
  Keep the credential digest private to session and approval binding. The
  AT transport rejects duplicate permission fields before claim. The
  broker checks this identity before consuming new-stream decisions, keeping
  decided approvals under their original TTL. Use unique action and round
  IDs independently of model call IDs and private checkpoints.
- `manager.go`: Agent CRUD, AgentRoute deletion guards, and the in-memory
  exclusive MCP-route attribution index. Unified ingress ownership is one-way from
  `AgentRoute.agent_id`; Agent persistence contains no ACP/builtin ingress ids.
  The manager implements `ResolveAgentID` (the
  `usage.AgentAttributor` seam). The index is derived from the definition
  generation on every commit, defensively: an MCP `route_id` that
  resolves to more than one agent is dropped from the map (and
  `ResolveAgentID` returns `ok=false`) rather than silently picking a last
  writer.
- `snapshot.go`: the deep-cloned, generation-swapped definition snapshot.
  `GetSnapshot(id)`, `Snapshot()`, and `HasAgent(id)` read only the immutable
  current generation and never touch the config store — they are the required
  lookups for per-request
  dispatch. Create/Update/Delete build and validate a complete prospective
  generation before the store write, then commit the snapshot swap after
  the store operation succeeds; `Refresh` decodes and deep-clones the complete
  store result before its swap and is serialized with CRUD across the complete
  List-to-commit window. `Recommit` republishes the loaded generation without a
  store read when external runtime records change. Returned values are deep clones (no pointer,
  slice, map, or topology field aliases the generation). Definition listeners
  (`AddDefinitionListener`) are three-stage: prepare runs before the snapshot
  write lock, commit runs under it, and cleanup runs afterward with a detached
  bounded context. Commit callbacks must be bounded and in-memory only and
  must never call `GetSnapshot`, `Snapshot`, `HasAgent`, or
  `SnapshotGeneration` (the snapshot mutex is not reentrant). Safety-sensitive
  state publication/retirement marks belong in commit so they precede new
  dispatch; store/process/transport I/O belongs in prepare or cleanup. The
  current prepare context is five seconds for one complete listener call, not
  five seconds per Agent. A listener that derives remote state for a full
  generation must reuse unchanged accepted entries by a local-input
  fingerprint, bound concurrency for entries that require remote work, cap
  each operation by the remaining prepare budget, and isolate one entry's
  failure from inherited entries.
  It must not degrade unchanged runtime state merely because Refresh/Recommit
  supplied the complete Agent slice or an unrelated Agent changed.
  An external-manager lifecycle callback that invalidates derived runtime
  readiness may schedule a coalesced `Recommit`, but only after the external
  mutation/callback locks are released; it must not synchronously re-enter the
  Agent manager. The listener's committed reverse dependency index limits such
  Recommits to records referenced by the current Agent generation.

LLM route references are shared dependencies and do not infer Agent identity.
Create/update and Bundle validation enforce exclusivity only for MCP routes.
Manager uniqueness checks reserve references from both persistence and the
published snapshot until pending mutations are recovered.
Admin LLM and MCP route deletion use `DeleteUnreferencedLLMRoute` and
`DeleteUnreferencedMCPRoute` to hold `writeMu` through both the reference check
and deletion callback. Gateway bootstrap wires
resource route existence/kind validation for Create/Update under the same lock;
validation and deletion callbacks must not reenter Manager mutations.

When composed by AgentGateway, ordinary definition writes, Refresh and Recommit
enter application coordination after acquiring writeMu. Do not invert this
order in route callbacks or credential listeners. The coordinator validates
direct route deletions against both persisted Agent references and the retained
definition generation; this preserves protection during failed readback.
The fallback attribution index contains MCP references only. Per-Agent usage
uses durable identity; only untagged exclusive MCP history may use route fallback.

Agents are a first-class gateway-bundle object (apply/export/validate) and have
an `agwctl agent` read surface; create/update flow through the bundle.
See `docs/design/agents-control-plane.md` for the cross-runtime direction and
`docs/design/builtin-agent-runtime.md` for the builtin runtime decisions and
invariants.

Create/Update publish authoritative timestamps read back from the store. SQLite
uses `TransactionalStore` to verify inside the transaction and roll back known
failures. Uncertain commits, nontransactional write/readback errors, and
failed listener preparation/commit produce a pending operation with a stable
ID. Snapshot inspection retains the last validated generation; new execution
must call CheckExecution and conflicting writes must fail until recovery.
Listener preparation/commit panics are contained without leaving the snapshot mutex locked; swap
occurs only after bounded listener commits finish. GetSnapshot alone is not new
execution admission. Recover rereads facts without another write; failed
attempts back off 1–30 seconds. Successful full Refresh also clears pending
state. Recommit does not clear an unverified write. Restart reconstructs facts
from persistence. Do not publish pre-storage metadata or replay failed writes.

MCP sharing remains an explicit Proposed handoff: current service-scoped upstream
sessions do not establish caller isolation. Preserve uniqueness and existing
attribution/query behavior until docs/design/mcp-route-sharing.md is implemented;
resource references alone never prove the caller's trusted Agent identity.
