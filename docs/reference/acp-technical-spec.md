# ACP Runtime Technical Specification

ACP is an Agent runtime backend. It is not a public service or route family:
the Agent owns process configuration inline under `runtime.acp`, and a unified
AgentRoute targets the Agent by `agent_id`.

## Configuration Model

```yaml
agents:
  - id: codex-main
    runtime:
      type: acp
      acp:
        launcher: codex
        cwd: /workspace
        allowed_roots: [/workspace]
        max_instances: 4
        permission_mode: deny
    routes: {}
    resources: {}
    policy: {}

agentRoutes:
  - id: agent-codex
    protocol: at
    agent_id: codex-main
    match_policy: {path_prefix: /agents/codex}
    auth_policy: {require_virtual_key: true}
```

The persisted stores are `agents` and the shared `routes` store. Databases or
bundles containing pre-unification ACP service or runtime-specific route fields
are rejected with `legacy_agent_runtime_config`; export them with the old binary,
migrate the bundle offline, then apply it to a fresh current database. Existing
inline ACP definitions can use [offline launcher repair](../guides/architecture-config-recovery.md#repair-acp-launcher-references).

Supported ACP fields are `launcher`, `args`, `cwd`, `allowed_roots`, `default_model`,
`env`, `config_overrides`, `idle_ttl`, `max_instances`, and `permission_mode`.
Agent, runtime and ACP field names must be unique even when capitalization
differs. Keys within `env` and `config_overrides` are case-sensitive.
An empty permission mode defaults to `deny`. Auto-approval requires an attached
turn stream. Session listing and transcript replay cancel permission requests.

### ACP process pool

Both servers use a single ACP manager per gateway. Host settings are startup
configuration. Use the `acp` block inside `agent_gateway`, Caddy JSON under
`apps.agent_gateway.acp`, or the corresponding standalone flags.

| Host option | Standalone flag | Default | Agent override |
| --- | --- | --- | --- |
| `default_idle_ttl` | `--acp-default-idle-ttl` | `60s` | `runtime.acp.idle_ttl` in integer nanoseconds. Explicit zero disables idle expiry. |
| `default_max_instances` | `--acp-default-max-instances` | 12 | Positive `runtime.acp.max_instances`. Omitted or zero inherits the host default. |
| `max_total_instances` | `--acp-max-total-instances` | 32 | All Agents share this limit. |

Host zeros select built-in defaults. Negative values are invalid. Use a Go
duration such as `90s` or `2m` for the Caddyfile and CLI. Caddy JSON also
accepts integer nanoseconds. Agent records and Bundles retain only declared
settings. An omitted `idle_ttl` inherits the host value, including on existing
records. Earlier versions could omit zero when saving an Agent. To keep live
writers indefinitely, explicitly set `idle_ttl: 0` on the updated gateway.

Idle time starts when the turn ends. The janitor checks every 30 seconds.
The manager also checks expiry before reuse, adoption and new starts at
capacity. Expiry releases the process. Use the original `session_id` to
continue a saved session with a load-capable adapter. A thread ID alone
cannot restore the conversation. If cleanup is already closing the writer,
a continuation or transcript read for that Agent and session returns HTTP 429
(`session_busy`). Retry after cleanup completes.

Writers count toward both caps from reservation through cleanup. A replacement
can reserve the closing writer’s slot but starts only after cleanup. Transient
session list and transcript connections consume only global capacity.
On each such connection, process startup, initialization and the subsequent
`session/list` or `session/load` request share a 30-second deadline. A shorter caller
deadline takes precedence. The gateway closes the connection on timeout.
The cap counts ACP slots, not OS threads or the adapter's own child processes.
Leave room for those when sizing a container. Separate gateways have separate
budgets.

Live reuse and adoption need no new slot. Under pressure the manager first
reclaims dead, expired or retired idle processes. A fresh turn or explicit
restore can replace an idle, reloadable writer on the same scoped thread,
workspace, model and configuration. Requests needing an unavailable slot
receive HTTP 429 before opening another process.

### Deployment launchers

The gateway reserves `codex` (`codex-acp`) and `opencode`
(`opencode acp --cwd <cwd>`) for its built-in launchers. Use `acpLaunchers`
in a GatewayBundle to register a deployment-owned ACP v1 stdio adapter.
Use `GET /admin/acp/launchers` to discover registered launchers and their
settings. The `is_custom` field identifies deployment-defined entries.
A launcher defines `command`, fixed `args`, and the optional `cwd_flag` parameter
name accepted by the adapter. Set the default directory for each Agent in
`runtime.acp.cwd`. This example assumes the adapter accepts the `acp` subcommand
and the `--profile` and `--cwd` options.

```yaml
apiVersion: gateway.agw/v1alpha1
kind: GatewayBundle
acpLaunchers:
  - id: coding-agent
    command: /opt/agents/bin/coding-agent
    args: [acp]
    cwd_flag: --cwd
agents:
  - id: reviewer
    name: Reviewer
    runtime:
      type: acp
      acp:
        launcher: coding-agent
        args: ["--profile", "review workspace"]
        cwd: /workspace
```

Run `agwctl apply -f gateway.yaml` against a running gateway. Apply sets
launchers before Agents. Each custom ID identifies one SQLite record.
Reapplying a changed definition replaces it and updates referring Agents'
effective launch settings. Apply skips identical definitions and rejects
repeated IDs within one file. `agwctl export` includes custom launchers.

The gateway passes each list entry as a single argument. It passes the shared
launcher arguments first, the Agent's optional `args` second, and the launcher
cwd flag and effective working directory last when configured. For the example,
the argument vector is `["acp", "--profile", "review workspace", "--cwd", "/workspace"]`.
The executable defines how it handles repeated flags.

Both hosts load the SQLite launcher registry at startup and publish changed
settings during apply. The gateway resolves
executables by name using its PATH and resolves explicit relative paths from
its own working directory. The gateway uses the effective directory as the
subprocess working directory and sends it in `session/new` and `session/load`,
including when `cwd_flag` is omitted.

The process must negotiate ACP v1 over stdio using JSON-RPC 2.0.
Session listing and loading require the advertised capabilities. The agent
controls persistence and concurrent loading. A session may become available
for replay after the first completed turn or after its owning process exits. Model
selection applies at session creation when `default_model` or the turn
`model` is supplied. The host sets the advertised `select` option with
`category: model`, then applies explicit `config_overrides`. An explicit
model requires an advertised model selector.

## Dispatch

```text
POST /<agent-route>/turn
  -> resolve AgentRoute.agent_id
  -> read Agent from the in-memory definition snapshot
  -> select runtime.type = acp
  -> read the agent_id keyed ACP host configuration snapshot
  -> acquire/create a fingerprint-matching pooled process
  -> run the native ACP prompt
  -> emit the common Agent SSE envelope
```

The HTTP request uses the Agent Turn Protocol (`at`) envelope:

```json
{
  "input": "Fix the failing test",
  "session_id": "optional-native-session",
  "options": {
    "version": "v1",
    "runtime": {
      "thread_id": "thread-1",
      "cwd": "/workspace",
      "model": "optional-override",
      "fresh_session": false
    }
  }
}
```

Each event carries `agent_id`, `run_id`, and a monotonically increasing
`sequence`. ACP-specific session/thread values remain backend extension data.

## Pool And Snapshot Invariants

- Runtime configuration is prepared from `Agent.runtime.acp` and its resolved
  deployment launcher.
- Pool ownership is keyed by `agent_id`, never a service ID.
- A change to the effective host configuration fingerprint, disabling an Agent,
  switching runtimes, or deleting an Agent retires stale instances. Active turns
  drain before final cleanup.
- A request cannot repopulate an instance with an obsolete fingerprint after
  retirement.
- Session-addressed turns adopt an already-bound live instance when possible.
- Exact run cancellation sends native `session/cancel` for that run and does
  not close an unrelated thread or process.

## Permissions

ACP permission handling is fail-closed. Agent-bound requests are published to
the common permission broker and retain only an opaque backend continuation.
List and decide them through:

```text
GET  /admin/agents/{agent_id}/permissions
POST /admin/agents/{agent_id}/permissions/{request_id}
```

The data plane also accepts the common AgentRoute permission/resume flow. ACP
option IDs are preserved exactly; flat boolean approval payloads are invalid.

## Sessions And Transcripts

Consumer endpoints use the matched AgentRoute and its VirtualKey policy:

```text
GET /<agent-route>/sessions?cwd=...&cursor=...
GET /<agent-route>/sessions/{session_id}/transcript?cwd=...
```

Operator endpoints are capability-gated and Agent-scoped:

```text
GET /admin/agents/{agent_id}/sessions
GET /admin/agents/{agent_id}/sessions/{session_id}/transcript
```

For turns and session reads, the gateway resolves symbolic links in the
working directory and allowed roots. It uses the resolved directory for
process startup, pool lookup and ACP requests. A link into a directory outside
the allowed roots is rejected. The gateway canonicalizes the optional `cwd` filter and checks advertised ACP
capabilities before calling session list or load. The Admin capabilities
response reports `sessions.discovery_pending: true` until the current Agent
configuration completes an ACP handshake. A first session list or transcript
request can perform that handshake. Subsequent capability reads reuse the
recorded result. ACP load support does not certify durability of session state.

A full update buffer fails the turn or transcript read. A turn that has already
started streaming reports an `error` event. A transcript read returns an
error response in place of partial history.

## Runtime Operations

```text
GET    /admin/acp/runtime
GET    /admin/acp/runtime/inflight
DELETE /admin/acp/runtime/agents/{agent_id}/threads/{thread_id}
```

Thread close is an ACP-specific destructive pool-recovery operation. Ordinary
cancellation uses `DELETE /admin/agents/{agent_id}/runs/{run_id}`.

## Errors

- malformed or unsupported common options, relative `cwd` or `cwd` outside `allowed_roots`: `400`
- missing AgentRoute or Agent: `404`
- disabled/non-executable Agent: normalized runtime error
- overlapping turns on one ACP scope or concurrent restores of one owned session across threads return `429`
- VirtualKey rate limit: `429` with `Retry-After`
- unsupported session capability: `501`
- native process or transport failure before streaming, including update buffer overflow: `502`
- unavailable runtime/backend: `503`

See [acp-api.md](acp-api.md) for endpoint examples and
[../architecture/acp-architecture.md](../architecture/acp-architecture.md) for
the runtime design.
