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
  identity. Use distinct keys for independent callers. Another owner cannot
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
- Turn-level events have their own additive event family (route kind
  `builtin`, a `builtin_usage_events` table following the same
  `InteractionEvent` + extension pattern). Do not overload the
  ACP event family: the dimensions differ (no service id, no permission
  flow, topology/sub-agent step counts instead).
- Fresh and resumed requests check trusted inbound depth before execution.
  Each declared child edge, the default deep general-purpose child and each
  planexecute role add one level for model calls.
  Siblings and loop iterations keep the same
  depth. A depth at or above a positive `policy.max_agent_depth` is blocked.
  The dispatcher's process-wide inbound limit remains independent.

## 9. Interrupt and human-in-the-loop (tool permissions)

**Problem.** A builtin agent executes MCP tools with external side effects the
moment the model asks. The ACP runtime already has a permission policy
(`deny`/`auto_approve`/`interactive`); builtin currently has only the implicit
equivalent of `auto_approve` over its declared tools. Operators need an
interactive mode where a human approves or refuses individual tool executions.

**Mechanism: ADK checkpoint interrupt/resume, not a blocking wait.** ACP
`interactive` blocks the in-flight turn: the SSE stream stays open, the
decision arrives on a side channel, and the waiting turn holds its resources.
That shape is forced by the external agent process, which cannot be paused.
The builtin host has a better primitive available — the eino ADK Runner's
interrupt/checkpoint/resume cycle (verified against v0.9.12):

- the approval gate wraps the `einotool` bridge at materialization time (the
  same layer as `observedTool`), so it covers every node of every topology,
  including sub-agents and the planexecute executor. On an unapproved call
  the wrapper returns `compose.Interrupt(ctx, info)` (stateless — a rerun
  re-invokes the gate with the same arguments, so there is no internal state
  to restore); the ADK
  ToolsNode folds it into a `CompositeInterrupt`, and the Runner (configured
  with a `CheckPointStore` and a per-turn `adk.WithCheckPointID`) serializes
  the full run state (gob; custom info/state types registered via
  `schema.RegisterName`) and ends the run iterator with an
  `AgentAction.Interrupted` event carrying `InterruptCtx` ids.
- the host resumes with `Runner.ResumeWithParams(ctx, requestID,
  &adk.ResumeParams{Targets: ...})`; the gated tool re-runs, reads the
  decision through `compose.GetResumeContext`, and either executes (allow) or
  returns a plain refusal tool message (deny) — deny is a tool *result*, not
  an error, so the model sees the refusal and continues the turn.

Between interrupt and resume the turn consumes nothing: no goroutine, no open
SSE stream, no `max_concurrent_turns` slot — only a checkpoint blob in memory.
That is the decisive advantage over porting the ACP blocking-wait shape, and
it is why this feature adopts the Runner primitive.

**Definition schema.** A root-level `permissions` block on `runtime.builtin`
(applies to the whole topology; per-node modes are deliberately out of scope):

```json
"permissions": {
  "mode": "auto_approve",
  "timeout_seconds": 600,
  "max_pending": 32,
  "auto_approve_tools": ["<connector_id>/<tool_name>", "..."]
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
  qualified as `service_id/tool_name` (bare names could collide across
  services). Validation requires every entry to resolve to a declared tool.
- Gateway-local middleware tools (`skill`, the plantask task tools,
  `tool_search`) are always exempt: they have no external side effects, and
  gating them would interrupt on bookkeeping.

**Agent Turn Protocol.** The event vocabulary gains `permission` (still a marked
subset of the ACP vocabulary). When a gated call interrupts:

1. every event in the streamed segment carries the stable logical `run_id`
   and `session_id`; the turn stream emits one `permission` event additionally
   carrying the top-level `request_id` (the checkpoint id, generated per turn),
   while its `data` contains `expires_at` and the pending tool calls — each
   with `call_id` (the model's tool-call id), `connector_id`, `name`, and
   `arguments`; parallel tool calls in one assistant step interrupt together
   and appear as one list;
2. the stream then ends with `done`, `stop_reason: "permission_required"`
   (the turn is suspended, not failed);
3. the client resumes with `POST /<agent-route>/turn` carrying
   `session_id` and a `permission` field instead of `input`:

```json
{
  "session_id": "s-1",
  "permission": {
    "request_id": "...",
    "decisions": [
      {"call_id": "...", "outcome": "allow"},
      {"call_id": "...", "outcome": "deny"}
    ]
  }
}
```

   The response is a new SSE stream continuing the turn to completion.
   Outcomes are `allow` and `deny`; a pending call absent from `decisions`
   is denied (fail-closed). `outcome: "cancel"` on the request level discards
   the checkpoint and ends the turn with `done`, `stop_reason: "cancelled"`,
   committing nothing.

There is no separate builtin `POST /<agent-route>/permission` operation: for ACP that
endpoint delivers a decision into a still-open stream, but for builtin the
decision *is* the continuation request and produces the continuation stream.
Reusing `/turn` keeps one ingress per route; `input` and `permission` are
mutually exclusive in one request.

**Pending-permission lifecycle (all in-memory, all fail-closed).**

- The checkpoint store is an in-process `adk.CheckPointStore` (map keyed by
  `request_id`, with `CheckPointDeleter` for cleanup). This is transient
  interrupt state with the same restart-loss semantics as sessions — it is
  *not* a hand-rolled durable checkpoint store; a stable Runner persistence
  implementation can replace it at this seam.
- Alongside the checkpoint the host keeps the turn's commit set (user
  message, partial transcript, event counts) so the resumed completion can
  commit the full exchange; an interrupted turn commits nothing.
- A session with a pending permission rejects new `input` turns with a
  client-correctable `permission_pending` error carrying the `request_id` —
  resume or cancel explicitly. (Silently discarding the pending work on new
  input was considered and rejected: fail-closed beats convenience here.)
- TTL expiry and agent definition updates both invalidate pending
  permissions: resume validates that the definition `updated_at` still
  matches the one the checkpoint was taken under, since a checkpoint must
  resume on the graph that produced it. An invalidated or unknown
  `request_id` is a client-correctable error; the session unlocks and the
  next `input` turn proceeds fresh.
- When `max_pending` is reached, a new interrupt fails its turn with
  `permission_capacity_exceeded` instead of storing a checkpoint.
- A resume request re-enters the normal turn pipeline: it acquires the
  session lock and a `max_concurrent_turns` slot exactly like an `input`
  turn, and runs under `turn_timeout_seconds`.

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
the same correlation ids; lazy TTL cleanup emits a linked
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

**Non-goals.** Durable pending permissions; per-node
permission modes; approval of anything other than MCP tool executions (model
calls and topology transfers stay ungated); model-native deferred/approval
tool protocols.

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
