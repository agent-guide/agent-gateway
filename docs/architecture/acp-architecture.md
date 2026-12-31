# ACP Runtime Architecture

## Scope

ACP is the gateway-owned process runtime for Agents such as Codex and
OpenCode. Since the unified Agent runtime cutover, ACP has no public service or
route object: process configuration lives inline in `Agent.runtime.acp`, and a
unified AgentRoute targets the Agent's stable `agent_id`.

The former standalone service and runtime-specific route management surfaces
were removed in the unified runtime cutover. Old databases are rejected by a
read-only startup preflight and must be converted with the offline migration
helper.

## Components

- `pkg/agent.Manager` owns persisted Agent definitions and the immutable
  in-memory definition snapshot.
- `pkg/gateway/agentroute` owns unified ingress matching and `agent_id`
  targeting.
- `pkg/agent/runtimebackend.ACPBackend` adapts common Agent execution to the native ACP
  runtime and maintains the canonical `agent_id -> session.Config` snapshot.
- `pkg/acp/launcher` owns the bundled Codex and OpenCode launch presets and the
  persisted launcher record format.
- `pkg/acp/session.Config` normalizes and validates ACP execution settings.
  The Agent references a deployment-owned launcher by name. Both gateway hosts
  load `acp_launchers` from ConfigStore. The backend combines the selected
  executable and shared arguments with `runtime.acp.args` before publishing
  Agent definitions. Process startup passes the shared arguments, Agent
  arguments, then the launcher-defined `cwd_flag` and effective directory when
  that flag is configured. `runtime.acp.cwd` supplies the Agent's default
  directory. The effective directory goes to the subprocess and the ACP session
  request even when the launcher omits the flag. Bundle apply
  sets custom launchers by ID through `POST /admin/acp/launchers` before
  applying the Agent definitions. `GET /admin/acp/launchers` lists the
  published built-in and custom configurations with an `is_custom` flag.
  Bundle export includes the custom definitions.
- `pkg/acp/client` provides one stdio client for all launchers. It sends
  standard ACP v1 requests and uses the same JSON-RPC transport for bundled
  `codex-acp`, OpenCode, and deployment-provided agents.
- `pkg/acp/session.Manager` owns process pools, native sessions, permissions,
  transcripts, and exact-run cancellation. Within the host, session setup,
  prompt streaming, option handling, and cached metadata have separate files.
- `pkg/agent/execution` owns common run IDs, event envelopes, capabilities,
  permission brokering, and normalized errors.

The dependency direction remains one-way: gateway adapters compose Agent and
ACP; `pkg/acp` does not depend on `pkg/agent`.

## Configuration And Publication

Agent create/update/refresh uses the three-stage definition listener protocol:

1. prepare validates and builds prospective runtime state outside the snapshot
   lock;
2. commit atomically publishes the Agent generation and accepted ACP
   fingerprint;
3. cleanup retires stale pools and drains obsolete continuation state with a
   bounded detached context.

Changes to effective host settings, disablement, runtime switches, and deletion
retire stale instances. The fingerprint covers the resolved command and
arguments. Active instances drain and idle ones close immediately. The native
manager rechecks the accepted owner fingerprint before inserting a newly
created process, preventing an old
request from repopulating retired state. Optional session capabilities are
recorded from the ACP handshake for the current fingerprint. The Admin
capabilities response reports discovery pending until an ordinary turn or
session read produces evidence.

A launcher update takes the Agent mutation lock, verifies the store operation
inside a transaction, and publishes revised ACP fingerprints for the loaded
Agent definitions after commit. The update reuses the ACP retirement and
cleanup path. Other runtime listeners remain idle.

## Request Flow

Clients use Agent Turn Protocol (`at`). The gateway exchanges native ACP
messages with the managed process.

```text
POST /<agent-route>/turn
  -> dispatcher matches kind=agent route
  -> validate VirtualKey and Agent rate limit
  -> resolve AgentRoute.agent_id from memory
  -> resolve Agent definition from immutable snapshot
  -> runtime registry selects ACPBackend
  -> ACPBackend reads the agent_id keyed session.Config snapshot
  -> native manager reuses or creates a fingerprint-matching process
  -> native ACP session/new or session/load + session/prompt
  -> common Agent SSE envelope
```

The route is independent of the runtime backend. Switching an Agent between
ACP and builtin does not change its route ID, URL, or VirtualKey allowlist.

## Pooling And Sessions

The Caddy app and standalone daemon supply the same host-owned
[pool settings](../reference/acp-technical-spec.md#acp-process-pool).
The backend resolves defaults before comparing effective configurations.
Unchanged settings retain their generation. The pool checks both the config
hash and generation so reverting an update cannot readmit an old request.
The manager reserves both owner and gateway capacity under the pool lock
before opening a writer. Transient readers reserve global slots. Detached
writers count against both limits through deferred cleanup. A replacement reserves
a slot and closes its victims before starting. No subprocess I/O holds the
pool lock. Exhausted requests receive HTTP 429.

Pools are keyed by Agent owner, thread/session scope, adapter, and accepted
configuration fingerprint. The manager preserves:

- dead-instance eviction and idle cleanup;
- per-Agent instance caps;
- session rebind to the already-live instance, including a new thread name
  for the same verified client, configuration, workspace and model;
- setup handshake timeouts and stderr capture;
- `fresh_session` isolation;
- bounded retirement of stale generations.

The common `run_id` is bound to the native ACP instance and protocol session.
Exact cancellation sends `session/cancel` to only that run. ACP thread close is
a separate destructive recovery action and must not substitute for ordinary
run cancellation.

ACP stdio request writes honor the caller's context. All writes have a
five-second upper bound. If cancellation interrupts an active write, the
transport closes because the pipe may contain an incomplete JSON-RPC frame.

## Request Diagnostics

An unsuccessful ACP `initialize` on a turn emits a warning with a bounded
cause, pool usage and gateway limit. Process exits include the exit code and
signal when available. Client cancellations skip the warning. Raw stderr
stays out of logs and public responses.

With DEBUG module logging enabled, ACP AgentRoute turns emit request-scoped
`acp:` records through the dispatcher's logger in both hosts. Records carry
`agent_id`, `run_id`, `trace_id`, and `span_id`; session-related records also
carry `session_id`. The explicit `timestamp` is RFC3339 UTC (ending in `Z`),
independent of the logger's console timestamp format. `elapsed_ms` measures
monotonic elapsed time from diagnostic context creation, and completed phases
include `duration_ms`, `success`, `cancelled`, and `deadline_exceeded`.

Records distinguish instance creation/reuse/adoption, process opening, and
session initialization. Individual ACP requests include `initialize`,
`session/new`, `session/load`, `session/set_config_option` (including model
selection), and `session/prompt`. Turn records cover config overrides, first
updates by kind, tool status updates, interactive permission waits,
post-result draining, and turn completion.
Permission wait completion reports delivery/setup failures separately from context
cancellation and deadline expiry.
The prompt loop emits a waiting record every ten seconds with event counts and
time since the last session update. These are host-observed updates, not a
measurement of provider time inside the subprocess. The first client write for
each event kind is logged before and after delivery; subsequent writes are
logged if they fail or take at least one second. A blocked synchronous write or
setup operation does not produce prompt-loop waiting records.

Logs contain no prompt/reply text, tool arguments/results, credentials,
permission payloads, or raw upstream errors. Tool diagnostics retain only the
allowlisted status and update count. Filter logs by `run_id` to compare phase
boundaries; runtime/permission Admin APIs provide live state, while transcripts
provide message history without a detailed timing timeline. Historical phase
records exist only for requests handled after this instrumentation is deployed.

## Permissions

Interactive permissions are fail-closed. Agent-bound requests are registered
with the common permission broker before being exposed publicly; the ACP
runtime retains native payloads and waiter state behind an opaque continuation
token. Decisions preserve the exact ACP option IDs and are claimed atomically
before the native waiter is resolved.

Public operations are Agent-scoped:

```text
GET  /admin/agents/{agent_id}/permissions
POST /admin/agents/{agent_id}/permissions/{request_id}
```

## Sessions And Transcripts

Consumer reads resolve through the AgentRoute and use its VirtualKey policy:

```text
GET /<agent-route>/sessions
GET /<agent-route>/sessions/{session_id}/transcript
```

Operator reads resolve through the Agent capability layer:

```text
GET /admin/agents/{agent_id}/sessions
GET /admin/agents/{agent_id}/sessions/{session_id}/transcript
```

The gateway checks advertised native capabilities before list/load and applies
the optional `cwd` filter only after symlink-canonicalizing both sides.
Transcript reads first try a transient connection. Codex can report
`thread_active_writer` while a pooled process owns the session. When the
JSON-RPC error code is `-32600` and the reported thread ID matches the
requested session, the manager can replay on the unique idle writer for that
Agent, configuration fingerprint, workspace and session. The writer must
advertise load support. The manager holds the same exclusive scope as a turn
throughout replay. An unavailable or busy writer yields HTTP 429.

Session reads cancel permission requests. Prompt streams and transcript reads
fail on update overflow. An overflow or interrupted pooled replay closes the
connection so pending history cannot reach the next turn.

## Runtime Diagnostics

ACP-specific diagnostics and pool recovery remain available without restoring
a separate config object:

```text
GET    /admin/acp/runtime
GET    /admin/acp/runtime/inflight
DELETE /admin/acp/runtime/agents/{agent_id}/threads/{thread_id}
```

Common run inspection and cancellation use:

```text
GET    /admin/agents/{agent_id}/runs
DELETE /admin/agents/{agent_id}/runs/{run_id}
```

## Observability

The dispatcher opens one interaction span after route and Agent resolution.
Usage records include the unified route ID/kind, `agent_id`, `runtime_type`,
common `run_id`, native thread/session dimensions when available, latency,
outcome, and token/event counts. Provider and MCP activity nested inside a
builtin Agent follows the same Agent attribution rules.

## Migration Boundary

New binaries run a read-only SQLite preflight before normal open. Legacy ACP
service rows, `kind=acp|builtin` routes, and Agent JSON containing service
ownership fields fail with `legacy_agent_runtime_config`. SQLite and Bundle
preflights match field names case-insensitively, including null ownership
fields, and leave ACP environment keys alone. Operators export
with the old binary and run `scripts/migrate-unified-agent-runtime`. Update the
resulting inline ACP definitions to use `launcher` before applying the bundle
to a clean store. The helper embeds
ACP service config into Agents, converts runtime-specific routes to
AgentRoutes, rewrites VirtualKey references, removes server timestamps, and
checks route-ID collisions across all families. For inline Agent definitions in
an existing SQLite store, see [offline launcher repair](../guides/architecture-config-recovery.md#repair-acp-launcher-references).

Client session and permission identifiers are not authority. The Gateway ACP
adapter binds them to authenticated dispatcher VirtualKey/route/runtime scope
and namespaces client threads. Admin inspection remains native and unfiltered.
Client listing preserves native cwd/cursor and metadata while filtering unowned
sessions; empty filtered pages can still carry the native next cursor. Ownership
is process-local and uses the existing HTTP client-binding LRU budget, without
a new fixed session TTL. Restart/eviction cannot authorize an explicit load;
start a new conversation. These checks add no platform resource/file services.
