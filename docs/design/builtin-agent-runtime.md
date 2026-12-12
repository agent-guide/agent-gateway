# Builtin Agent Runtime

Capability status: **Implemented**.

## 1. Purpose

This document is the authoritative product and technical design for
`runtime.type = "builtin"`: agent definitions materialized and executed
inside the gateway process by the eino ADK host.

This document owns the builtin definition schema, materialization and session
lifecycle, topology and middleware behavior, route protocol, observability,
interactive permissions, operator cancellation, and builtin-specific limits.

Related documents deliberately own different concerns:

- [Agents Control Plane](agents-control-plane.md) defines the shared `Agent`
  identity, resources, policy, attribution, runtime-backend contract, and
  external Workflow Activity boundary across `acp`, `http`, and `builtin`.
- [Eino Capability Reuse](eino-reuse.md) records which eino/eino-ext
  capabilities the repository adopts, defers, or rejects and why.
- This document defines how the builtin runtime itself works. Other documents
  should summarize and link here rather than duplicate its schema or lifecycle.

## 2. Position in the agent control plane

The gateway is an external agent control plane first. Hosting in-process
agents is a bounded extension of that product position, not a return to the
removed `pkg/llm/agent` reasoning loop.

The gateway owns the builtin agent definition, lifecycle, governance,
resources, and observation, while eino ADK owns the reasoning loop,
interrupt/resume machinery, cancellation primitives, and parameterizable
multi-agent topologies. Builtin remains the third runtime type behind the same
`Agent` model:

- `acp`: the gateway owns an external process lifecycle.
- `http`: an external service owns its lifecycle.
- `builtin`: there is no separate process; the gateway materializes a
  persisted definition in-process.

Builtin Agents use shared LLM routes for models and declared Connectors
for tools. A Connector can expose MCP or HTTP API tools.
Cross-runtime concepts and cardinality rules remain authoritative in
[Agents Control Plane](agents-control-plane.md).

## 3. Model: the agent is data, not a program

eino ADK is a library, not a runnable agent binary, so the builtin runtime
cannot "start" an agent the way the `acp` runtime spawns `codex-acp`. Instead
the gateway ships **one generic ADK host**, compiled into `agw`/`agwd`, and a
builtin agent degenerates into a persisted definition under
`runtime.builtin`. "Starting" the agent means the host materializes the ADK
object graph — `adk.ChatModelAgent` plus tool adapters plus topology, driven by
an `adk.Runner` — from that definition, in-process. No new process, no new
binary. This is the `provider_type` pattern lifted to the agent layer:
compile-time capability, runtime configuration.

## 4. Definition schema

```json
{
  "runtime": {
    "type": "builtin",
    "builtin": {
      "model": { "llm_route_id": "chat-main", "model": "smart",
                 "retry": { "max_retries": 2 } },
      "system_prompt": "You are a triage agent...",
      "generation": { "max_tokens": 8192, "temperature": 0.2 },
      "tools": [
        { "connector_id": "filesystem-tools", "tools": ["read_file", "list_dir"] }
      ],
      "topology": {
        "kind": "single",
        "sub_agents": []
      },
      "middlewares": {
        "summarization": { "enabled": true },
        "agentsmd": {
          "enabled": true,
          "docs": [ { "path": "AGENTS.md", "content": "# Rules\n..." } ]
        },
        "reduction": { "enabled": true, "max_tokens_for_clear": 120000 },
        "toolsearch": { "enabled": true },
        "plantask": { "enabled": true },
        "skill": {
          "enabled": true,
          "skills": [ { "name": "pdf-report", "description": "...", "content": "# Steps\n..." } ]
        },
        "patchtoolcalls": { "enabled": true }
      },
      "limits": { "max_concurrent_turns": 4, "turn_timeout_seconds": 600 }
    }
  }
}
```

Schema rules:

- **`model`** names an LLM route listed in `routes.llm_route_ids`.
  Each Generate or Stream call resolves its current published snapshot.
  Credential scheduling and candidate fallback use that snapshot for the
  entire call. Streaming and tool requirements include bound options, role
  tools and tools introduced by middleware. Shared routes retain usage
  attribution to the executing Agent. A child or planexecute role inherits
  the entire parent model when its model is omitted or empty. A nonempty
  override must specify its own `llm_route_id`. The root and implicit
  single-node leaves count toward the four-level topology limit.
- **`model.retry.max_retries`** accepts 1–5. ADK retries a complete routed
  call after candidate fallback for upstream HTTP 429 or 5xx responses.
  It skips local routing and decoding failures, cancellation and deadline
  errors. A graph with retries enabled
  buffers each message's deltas until the attempt succeeds, so initial
  output can arrive later. Failed attempts still have LLM usage spans.
  Validation rejects retry on planexecute roles and their inherited model.
- **`tools` reference gateway-managed Connectors** listed in
  `resources.connector_ids`. The in-process `pkg/connector/einotool` adapter
  exposes selected MCP and HTTP API tools to ADK through the Connector
  Resolver and Lease. Connector admission applies to each invocation.
- **`topology.kind`** enumerates what ADK exposes as parameterizable
  structure: `single`, `sequential`, `parallel`, `loop`, `supervisor`,
  `planexecute`, `deep`. `topology.max_iterations` bounds the kind's
  iteration loop (loop rounds, planexecute execute-replan rounds, deep
  reasoning iterations). A zero or omitted loop bound means **10 rounds**.
  An ordinary text answer completes a step. Early exit requires an ADK
  loop break, cancellation or failure. Planexecute and deep keep their ADK
  defaults. Sequential, parallel and loop nodes require tools to be declared
  on the child that runs them. These three workflows and planexecute reject
  enabled root middleware.
- **`planexecute` configures its roles through `topology.plan_execute`**
  (`planner`/`executor`/`replanner`), not `sub_agents`. Every role inherits
  the node's model unless it overrides `model`/`generation`; the executor is
  the only role that runs Connector tools (its `tools` replace the node's
  selection, and its `max_iterations` bounds the inner tool-call loop). The
  planner and replanner emit plans through forced tool calling, so their
  models always resolve with `RequireTools`. The whole block is optional.
- **`deep` reuses the node's own fields** — model, `system_prompt` as the
  head instruction, tools, and optional `sub_agents` the head fans out to
  through the prebuilt's task tool (the prebuilt adds a general-purpose
  sub-agent by default, so `sub_agents` may be empty). The head always
  resolves with `RequireTools` (it drives `write_todos` and the task tool);
  filesystem/shell backends stay unset — a builtin agent has no workspace to
  hand out.
- **Sub-agents are inline child definitions, not references to other
  `Agent` objects.** Entries in `topology.sub_agents` are nested definition
  objects (same schema, minus `limits`) that exist only as internal nodes of
  this one agent. They have no first-class identity, no separate usage
  attribution, and no admin surface. Referencing another `Agent` as a
  sub-agent would make one agent a fan-out container over other agents'
  runtimes — exactly what the [agent cardinality rules](agents-control-plane.md#51-agent) exclude;
  coordinating first-class agents belongs to an upper-layer Business Workflow,
  not builtin topology.
- **`middlewares`** toggles the ADK middlewares that are safe as
  configuration; each is off by default, and they apply to the root
  definition's chat-model nodes (a single node, the supervisor head, the
  deep head). Registration order is fixed — patchtoolcalls, reduction,
  summarization, skill, plantask, toolsearch, agentsmd — so dangling tool
  exchanges are completed before anything else reads the history,
  tool-output bloat is cleared before summarization counts tokens, tool
  visibility is derived after the context managers settle the history, and
  the agentsmd injection stays invisible to all of them.
  - `summarization` compacts the context with the agent's own model once
    `trigger_tokens` is exceeded. The root's `AfterAgent` hook captures
    the resulting working history, including messages added after compaction.
    Only a successful completion publishes it. System instructions and
    transient document injection stay out of the saved history.
  - `agentsmd` injects **inline virtual documents** (`docs`, each
    `path` + `content`, with `@import` between docs) transiently at
    model-call time; the injection never enters the session history. Docs
    are inline by design: a builtin agent has no workspace, and host
    filesystem paths would let a config-store object read arbitrary
    gateway-visible files into model context. A host-filesystem variant
    would need gateway-level allowed-roots gating first.
  - `reduction` runs **clear-only**: past `max_tokens_for_clear`
    (a chars/4 estimate), older tool-call outputs become placeholders,
    keeping the most recent `clear_retention_suffix_limit` exchanges and
    skipping `clear_exclude_tools`. Clearing is lossy — the
    truncation/offload phase needs a file backend plus a `read_file` tool
    the agent does not have, so it stays disabled until a workspace design
    lands.
  - `toolsearch` withholds the node's Connector tools from the model's tool list
    and exposes a `tool_search` meta-tool that loads them on demand — for
    definitions whose Connectors expose many tools. Requires the
    definition to declare `tools`. Client-side search only (the
    model-native variant needs deferred-tool support the gateway's
    providers do not expose), and the tool list changing between calls can
    invalidate the upstream prompt cache. When reduction is also enabled,
    `tool_search` results are auto-excluded from clearing — visibility of
    loaded tools is re-derived from those results on every call.
    Summarization compaction can still swallow them; the model then simply
    searches again.
  - `skill` gives the model a `skill` tool over **inline virtual skills**
    (`skills`, each `name` + `description` + `content`): the tool
    description advertises every skill, and invoking one returns its
    instructions as the tool result. Inline execution only — the schema
    exposes no context/agent/model frontmatter, so fork-mode sub-agent
    execution and per-skill model overrides are structurally unreachable.
    Skills are inline for the same workspace/security reason as agentsmd
    docs. A skill result is an ordinary tool output to reduction: clearing
    may replace it with a placeholder, and the model re-invokes the skill
    if it needs the instructions again (operators can pin skills with
    `clear_exclude_tools: ["skill"]`).
  - `patchtoolcalls` inserts a placeholder tool result for any tool call in
    the history that has no corresponding response, so a structurally
    incomplete history never makes a strict upstream (tool_use/tool_result
    pairing) reject the request. Purely defensive: the host only commits
    successful turn transcripts, but a model that emits tool calls on a
    node without tools produces exactly such a transcript.
  - `plantask` gives the model TaskCreate/TaskGet/TaskUpdate/TaskList tools
    for maintaining a structured task list. The task board is
    **session-scoped in-memory storage** riding on the session object — it
    is evicted with the session, shares the documented restart-loss
    semantics, never leaks between conversations, and is capped (256 files,
    256 KiB per file, 1 MiB total)
    so a runaway model cannot grow it without bound. The task tools stay
    statically visible even under toolsearch, which only gates the node's
    Connector tools.

## 5. Escape hatch: compiled-in custom agents

Definitions cover parameterizable structure. An agent that needs custom Go
logic (bespoke tools, custom graph nodes) uses the repository's established
extension pattern instead: implement a builtin-agent factory SPI, register it
(mirroring `provider.RegisterProviderFactory`), and blank-import the package in
`cmd/agw/main.go`, `cmd/agwd/main.go`, and `cmd/agwctl/main.go` (agwctl
needs it so bundle `validate`/`apply` can check the factory name). The
definition selects it with `topology.kind = "custom"` plus a `factory` name;
validation rejects a factory name absent from the linked registry — the same
contract `provider_type` has today.

## 6. Generic host and lifecycle

The host in `pkg/agent/builtin` executes the Agent snapshot admitted by the
backend. Direct calls through the gateway read the same in-memory snapshot.
The hot path requires no Agent ConfigStore lookup.

- The cache keys graphs by Agent ID, canonical definition fingerprint
  (including timestamps) and Connector generation. Concurrent cold calls
  share one builder. Each waiter keeps its own deadline. A late builder
  cannot publish a retired definition. Existing runs drain on their graphs.
- Each segment starts its deadline before session waiting and construction.
  The default timeout is 600 seconds. Same-session requests serialize before
  taking a slot. The default limit of four active segments applies across
  graph replacements for the same Agent. Capacity exhaustion returns 429.
- Session ownership binds the Agent, runtime definition, ingress route and
  VirtualKey. Callers on a route without a VirtualKey share that route's
  identity. Use distinct keys for independent callers. Reissuing a VirtualKey
  under an existing ID does not transfer ownership. Another owner cannot
  reuse a live session ID, read its cursor or consume its approval. Runtime
  changes, disabling or removal retire sessions. Metadata-only edits retain
  conversations. Each Agent has up to 128 sessions with a one-hour idle TTL.
- Sessions keep a suffix of complete user turns, bounded by 200 messages and
  4 MiB of encoded messages. Oversized turns are dropped whole. Task boards,
  conversations and Runner checkpoints are process-local. Restart loses them.
- The common sequencer maps errors to fixed public payloads. A synchronous
  failure can set the HTTP status. A failure after streaming begins produces
  a single terminal SSE error. Native exception text stays internal.

## 7. Execution surface

- **Data-plane ingress**: a builtin agent is exposed through the unified
  `POST /<agent-route>/turn` streaming SSE endpoint, so clients and the
  frontend keep one turn interaction language across runtimes. ADK Runner
  events map onto the supported common turn events (`delta`, `content`,
  `tool_call`, `usage`, `done`, and `error`).
- **Unified turn adapter**: builtin is registered as a turn-first
  `agentexecution.Backend`; AgentRoute is its only public ingress.
- **External Workflow Activity**: an upper-layer Worker invokes the same
  AgentRoute/turn adapter as any other caller. Temporal or another external
  engine may own durable business state, but it does not make the builtin
  runtime's in-memory session/checkpoint state durable. Persistence remains a
  backend capability, not a gateway Workflow layer.

## 8. Observability and attribution

- The dispatcher begins the turn interaction span and stamps the builtin
  route's target `AgentID` explicitly, so builtin attribution never depends
  on the route → agent index and is always exact.
- Inner LLM calls flow through the `RoutedProvider` and produce
  `llm_usage_events` as usual; inner MCP tool calls flow through
  `pkg/connector` and produce `mcp_usage_events`; both inherit `agent_id`
  from the turn context.
- Builtin events use `builtin_usage_events`. The initial segment records
  `turn` and continuations record `resume`. A permission interrupt has
  result status `interrupted` and the wire stop reason `permission_required`.
  Errors and cancellations after streaming begins record `success=false`
  with the committed HTTP status and a normalized error type.
- Fresh and resumed requests check trusted inbound depth before execution.
  Each declared child edge, the default deep general-purpose child and each
  planexecute role add one level for model and Connector calls.
  Siblings and loop iterations keep the same
  depth. A depth at or above a positive `policy.max_agent_depth` is blocked.
  The dispatcher's process-wide inbound limit remains independent.

## 9. Interrupt and human-in-the-loop (tool permissions)

The host uses Eino ADK checkpoint interrupt and resume. Declarative tools and
compiled factories that use `FactoryDeps.Tools` share one Connector Lease
gate. The gate runs before observation. Only executed calls open an MCP
child span. Linked Go factories are trusted code. The gate covers calls
through the supplied dependency and cannot mediate arbitrary Go side effects.

On the first gated invocation, `compose.Interrupt` records the connector,
tool name, model call ID and arguments. The Runner saves the graph under a
private checkpoint key. Each root interrupt target receives a unique public
action ID. On `Runner.ResumeWithParams` the Lease verifies that the approved
call matches all four fields and consumes that approval once. A refusal is a
tool result that lets the model continue. A suspended turn holds no execution
slot, open stream or waiting worker.

**Definition schema.** A root-level `permissions` block on `runtime.builtin`
(applies to the whole topology; per-node modes are deliberately out of scope):

```json
{
  "permissions": {
    "mode": "interactive",
    "timeout_seconds": 600,
    "max_pending": 32,
    "auto_approve_tools": ["filesystem-tools/list_dir"]
  }
}
```

- `mode`: `auto_approve` (default — exactly today's behavior) or
  `interactive`. There is no `deny` mode: builtin tools are operator-declared
  allowlists already; a fully denied toolset is a definition without tools.
- `timeout_seconds`: pending-decision TTL, fail-closed (default 600).
- `max_pending`: cap on simultaneously pending permissions per agent
  (default 32). Pending permissions hold no turn slots, so without a cap they
  could accumulate without bound.
- `auto_approve_tools`: bypass list in `interactive` mode, entries fully
  qualified as `connector_id/tool_name` (bare names could collide across
  services). Validation requires every entry to resolve to a declared tool.
- Gateway-local middleware tools (`skill`, the plantask task tools,
  `tool_search`) are always exempt: they have no external side effects, and
  gating them would interrupt on bookkeeping.

**Agent Turn Protocol**

1. The `permission` event carries a stable `run_id` and `session_id`.
   Its top-level `request_id` identifies this approval round. Each new
   interrupt issues a fresh request ID, even during a resume.
2. Read `data.expires_at` and `data.calls[]`. Each call contains
   `action_id`, `call_id`, `connector_id`, `name` and `arguments`.
   Use the opaque `action_id` to decide. Model-generated `call_id` values
   are for correlation and can repeat across parallel nodes.
3. After `done` with `stop_reason` set to `permission_required`, send
   the following body to `POST /<agent-route>/turn` using the original
   route and VirtualKey. Substitute the current request and action IDs.

```json
{
  "session_id": "s-1",
  "permission": {
    "request_id": "perm-...",
    "decisions": [
      {"action_id": "action-1", "outcome": "allow"},
      {"action_id": "action-2", "outcome": "deny"}
    ]
  }
}
```

Omitted actions are denied. Sending `permission.outcome` set to `cancel`
without decisions discards the turn. A request must supply exactly one of
`input` and `permission`. A suspended session rejects fresh input.

**Approval lifecycle**

- The common broker is the sole expiry scheduler and atomic claim owner.
  Admin decisions return `resume_required: true`. They disappear from the
  undecided list, remain subject to the original deadline and retain their
  Host checkpoint. The owning caller resumes by sending only `request_id`
  inside `permission`. A second decision cannot replace the Admin decision.
- The backend checks request shape, runtime options, depth, owner, run,
  session and action IDs before consuming a decision. Invalid submissions
  leave the approval available for correction. A successful claim is
  one-shot. Omitted actions cannot authorize a tool.
- The Host stores the private checkpoint, cursor and uncommitted history.
  It binds the broker's private claim token to the approval round and
  checks that token when taking the checkpoint. Direct in-process Host
  callers cannot override a broker decision with public IDs. Standalone
  Host calls without a broker check the deadline on resume.
  A resume requires unchanged Agent and Connector generations and matching
  fingerprints for the Agent's declared LLM routes. A mismatch prevents
  tool execution. Expiry, cancellation, definition retirement, failed
  delivery and failures after claim clean up the checkpoint, session pin
  and run. Each approval round pins its own request ID.
- A suspended turn counts toward `max_pending` until claimed or retired.
  A resume uses the same serialization, deadline, concurrency and
  cancellation path as a new turn.

**Observability.** The interrupted segment finishes its builtin turn span as
`success` with `result_status: "interrupted"` and a `permission` entry in the
event counts; the resumed segment is a new span with `operation: "resume"` on
the same session. Inner LLM/MCP child spans attach to whichever segment
executed them. One stable `run_id` identifies every segment of the logical
turn, while `session_id` and `request_id` remain explicit on SSE events,
SQLite usage events, the Admin runtime view, and OTLP attributes. Because a
resume is a new asynchronous HTTP request and therefore starts a new trace,
its usage event persists the checkpoint-producing trace/span ids and the OTLP
exporter reconstructs them as an OpenTelemetry Span Link. Cancellation keeps
the same correlation ids. Broker expiry emits a linked
`permission_expire` builtin lifecycle event with `result_status: "expired"`.
The expiry event remains available in builtin event and interaction listings,
but request-oriented summaries exclude it so it cannot inflate request/success
counts or skew average request latency. The interaction listing projects the
link trace/span ids for direct operator inspection.

**Admin surface.** `GET /admin/builtin/runtime` lists host entries and pending
permissions, while `GET /admin/builtin/runtime/inflight` lists active turns.
Common permission inspection and decisions use
`/admin/agents/{id}/permissions` so runtime-specific diagnostics do not create
a second logical control surface.

**Scope.** The approval policy covers Connector tool calls across the topology.
Model calls, transfers and local middleware tools remain outside the gate.
There is no durable approval storage or model-native deferred tool protocol.

## 10. Operator turn cancellation (force / graceful)

The builtin host uses the eino ADK
Runner cancel primitive (`adk.WithCancel` → `AgentCancelFunc`, `CancelMode`;
`eino-reuse.md` §5) for operator-initiated cancellation.

**Mechanism.** `Host.ServeDefinition` passes `adk.WithCancel()` to the Runner
on both fresh and resumed segments. It registers the returned cancellation
function in an in-memory activity registry keyed by
`(agent_id, run_id)`. An old graph can drain while a replacement reuses a
session ID. Session-only cancellation requires a single matching run. The entry is removed when the run
returns. Two modes:

- **force** (`CancelImmediate`, default): abort now — the in-flight model or
  tool step is abandoned and the turn ends immediately. Cancellation propagates
  recursively through nested topology nodes. This is the answer for
  stuck turns; the operator does not wait for `turn_timeout_seconds`.
- **graceful** (`CancelAfterChatModel | CancelAfterToolCalls` with a grace
  timeout and recursive propagation): stop after the current model/tool step
  completes, including inside a nested agent, escalating to immediate if no
  safe point is reached within the grace period, so a graceful cancel of a
  genuinely stuck turn still terminates.

The Runner surfaces the cancel as an `adk.CancelError` on the event stream;
the host maps it to a `done` event with `stop_reason: "cancelled"` on the
turn's own SSE stream and discards the partial exchange (the session is
released, never committed, so history is untouched). A checkpoint saved on
cancel of an interactive turn is deleted along the existing cleanup path. The
turn span records `result_status: "cancelled"`.

**Admin surface.** `GET /admin/builtin/runtime` also carries an
`in_flight` slice (agent id, session id, operation, topology kind, started
at); `GET /admin/builtin/runtime/inflight` is the dedicated list (mirroring
`/admin/acp/runtime/inflight`). Logical cancellation uses
`DELETE /admin/agents/{agent_id}/runs/{run_id}` with the backend's advertised
force/graceful modes. The builtin runtime family remains diagnostic and does
not duplicate common run control. agwctl exposes `builtin-runtime inflight`
for diagnostics and `agent cancel` for logical cancellation.

**Non-goals.** Resumable pause (a paused-then-resumed turn) is not in scope:
graceful stop ends the turn, it does not suspend it for later continuation.
Cancelling a queued turn that has not yet acquired its run (still waiting on
the session serial or the concurrency slot) is not exposed — such a turn is
the caller's to abandon by disconnecting.

## 11. Current constraints and open design questions

The following limits are part of the current capability boundary or require a
separate shared design:

- **Durable sessions and checkpoints:** sessions and checkpoint state are
  in-memory. Adopt Runner-managed persistence only after eino exposes a stable
  persistence seam; do not create a competing gateway state engine.
- **Budget enforcement:** builtin execution must use the shared control-plane
  budget model rather than a runtime-specific token, cost, or turn budget.
- **Administrative HITL continuation:** data-plane permission continuation is
  supported. A headless Admin decision flow requires an event destination for
  the resumed turn before it can be introduced safely.
- **Permission scope:** interactive permissions gate MCP executions. Topology
  transfers and sub-Agent routing are not gated.
- **Workspace-backed middleware:** filesystem middleware and reduction offload
  require a gateway workspace and allowed-roots contract. Agent instructions
  remain inline and reduction remains clear-only.
- **External durable orchestration:** external Workers may call AgentRoute, but
  their durable history does not make in-memory builtin sessions durable.

The turn event vocabulary and operator cancellation contract are closed:
builtin exposes the documented common subset, and supports force and graceful
cancellation. Definition updates drain turns on the old graph unless an
operator explicitly cancels them.
