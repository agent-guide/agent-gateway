# pkg/agent/builtin — AGENTS.md

Scope: the in-process eino ADK host for agents with
`runtime.type = "builtin"`. The root and parent `AGENTS.md` files apply. The
design source of truth is `docs/design/builtin-agent-runtime.md`; current
runtime structure belongs in `docs/architecture/architecture-overview.md`.

## Runtime invariants

- One host owned by `AgentGateway` serves all builtin agents. Materializations
  are cached by agent id and definition version; updates affect the next turn
  while existing turns drain on their current graph. Definition commits remove
  obsolete graphs and claim old continuations using bounded in-memory work;
  cleanup removes only retired checkpoints. When a builtin leaves service,
  capture its active runs at commit for cancellation after publication.
  Fence late builds and permission
  registration by definition version. CloseContext rejects new turns, cancels
  running/queued turns and waits within its caller's budget.
- Resolve models through the agent's LLM route and wrap the resulting
  `RoutedProvider` with `einomodel`. Tool-calling nodes must request
  tool-capable route candidates. Resolve MCP tools through `einotool`, with
  missing named tools failing closed.
- Enforce disabled-agent, concurrency, timeout, session-cap, and panic handling
  fail-closed. Same-session turns serialize before taking a concurrency slot;
  never let a waiting turn consume `max_concurrent_turns` capacity.
- Sessions and permission checkpoints are intentionally in memory. Do not add
  an ad-hoc durable checkpoint format; follow the design document's persistence
  plan.
- Every fresh or resumed turn must register cancellation by
  `(agent_id, run_id)` before session waits and graph construction.
  Session cancellation requires one unambiguous run
  across draining and current graphs. Cancellation discards the uncommitted partial
  exchange and emits `done` with `stop_reason: "cancelled"`.
  Both force and graceful cancellation must propagate recursively into nested
  topology nodes; cancelling only the outer Runner leaves child model calls alive.

- Execute the admitted snapshot. Coalesce cold builds and fence publication
  with the full definition fingerprint and Connector generation. Start the
  deadline before queueing or construction. Count active segments across
  graph replacements. Resolve published LLM routes per call, and check
  declared route fingerprints on resume.
- Bind sessions and cursors to trusted client scope. Retire sessions on
  runtime change. Commit compacted root history only on success. Keep
  complete turns within 200 messages and 4 MiB. Ordinary loops default
  to 10 rounds. Check depth on both segments and nested calls.
  The default `deep` child shares its parent's dependencies. Count its
  delegation once, just like a declared child.
- Use ADK `ShouldRetry` only for `provider.UpstreamError` with status 429
  or 5xx. Skip local HTTP errors. Discard failed attempt deltas and let the public
  sequencer emit sanitized terminal errors. Preserve segment deadlines as
  backend timeouts even if the provider loses the cancellation cause.

## Permissions and middleware

- Interactive MCP tool permission uses the ADK checkpoint/resume cycle. It
  releases the stream, goroutine, and turn slot while awaiting a decision.
  Expiry, definition mismatch, capacity exhaustion, omitted decisions, and new
  input on a suspended session all fail closed.
- The common Agent permission broker is the sole expiry scheduler and atomic
  claim owner. The builtin permission registry is an opaque continuation store;
  it must not independently sweep expired checkpoints. Bind the private broker
  token to the Host checkpoint and verify it at removal. Direct unbrokered
  Host calls check the deadline when resuming.
- Public request IDs rotate per interrupt. Assign one opaque action ID per
  target and keep the ADK checkpoint key private. Only the broker claims
  the decision, including decisions previously submitted by Admin.
- The approval gate wraps the Connector Lease before observation for
  declarative and factory tools, so
  denied or interrupted calls do not open MCP child spans. Builtin middleware
  tools (`skill`, `plantask`, `tool_search`) are never permission-gated.
- Preserve middleware order: `patchtoolcalls` → `reduction` → `summarization`
  → `skill` → `plantask` → `toolsearch` → `agentsmd`.
- `agentsmd` and skills use inline virtual documents, never host filesystem
  paths. Reduction remains clear-only until a supported offload/read path
  exists. Plantask state is session-scoped and in memory.

## Observability and registration

- Parent inner LLM and MCP spans under the builtin turn span and retain
  `agent_id`/`run_id` correlation. Permission resume starts a new trace linked
  to the checkpoint-producing span.
- Custom factories receive observed model/tool dependencies too; do not
  double-wrap factory tool calls. Merge cumulative streaming token snapshots
  by field so later partial usage cannot erase input/cache usage.
- Turn events use the shared vocabulary subset: `session`, `delta`, `content`,
  `tool_call`, `usage`, `permission`, `done`, `error`.
- Register custom Go agents with `builtin.RegisterFactory`. Blank-import each
  factory package in `cmd/agw/main.go`, `cmd/agwd/main.go`, and
  `cmd/agwctl/main.go`.

Builtin tool bridges and custom factory dependencies use `connector/execution.Resolver`
and retained `Lease` exclusively. Observation wraps the Lease and preserves its
descriptor, catalog, generation rejection and full CallOutcome; no ToolCaller fallback.
