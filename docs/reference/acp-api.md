# ACP Agent API Reference

Clients invoke ACP Agents through Agent Turn Protocol (`at`). Replace
`<agent-route>` with the configured route prefix and authenticate according to
its VirtualKey policy.

## Stream A Turn

```text
POST /<agent-route>/turn
Content-Type: application/json
Authorization: Bearer <virtual-key>
```

```json
{
  "input": "Reply with one sentence",
  "session_id": "optional-session-id",
  "options": {
    "version": "v1",
    "runtime": {
      "thread_id": "thread-1",
      "cwd": "/workspace",
      "model": "optional-model",
      "fresh_session": false
    }
  }
}
```

For a new session, omit `session_id`. To continue, use the ID from a `session`
event received with the same route and VirtualKey. To move an idle session
to a different `thread_id`, supply its ID and keep the workspace, model and
Agent configuration unchanged. To start over, set
`options.runtime.fresh_session` to `true` and omit `session_id`. If an owned
ID is supplied with this flag, the fresh turn still starts a new session
and leaves the old ID bound to its original conversation.
At either [ACP process limit](acp-technical-spec.md#acp-process-pool), a fresh turn or explicit restore can release the oldest
idle process on that same thread, workspace and model if the adapter supports
`session/load`. Persistence depends on the adapter. When no eligible slot is
available the gateway returns HTTP 429.

The response is SSE. Event data uses the common envelope:

```json
{
  "agent_id": "codex-main",
  "run_id": "run-...",
  "sequence": 1,
  "event": "session",
  "session_id": "..."
}
```

Subsequent events can include `content`, `tool_call`, `permission`, `usage`,
`done`, or `error` payloads. Use the returned `run_id` for exact cancellation.

## Sessions And Transcript

```text
GET /<agent-route>/sessions?cwd=/workspace&cursor=...
GET /<agent-route>/sessions/{session_id}/transcript?cwd=/workspace
```

Both requests use the AgentRoute's VirtualKey policy. Each listed session
includes its native `cwd`. Pass it to the transcript request or a later turn
when the workspace differs from the Agent default. The first request can
discover the Agent's ACP session capabilities. Session reads cancel any ACP
permission requests. For Codex sessions with an exclusive writer, the gateway can read history
through the idle process. If the writer is busy or outside this gateway, the
read returns HTTP 429. Retry after the turn ends or the external client releases
the session. Transcript reads return an error if the update buffer
overflows.

## Agent Admin Operations

```text
GET    /admin/agents/{agent_id}/capabilities
GET    /admin/agents/{agent_id}/runs
DELETE /admin/agents/{agent_id}/runs/{run_id}?mode=force
GET    /admin/agents/{agent_id}/permissions
POST   /admin/agents/{agent_id}/permissions/{request_id}
GET    /admin/agents/{agent_id}/sessions
GET    /admin/agents/{agent_id}/sessions/{session_id}/transcript
```

The capabilities endpoint reports `sessions.discovery_pending: true` until
the current ACP configuration has completed a handshake. Session listing,
resume, and transcript support reflect the Agent's advertised capabilities
after that handshake.

An ACP permission decision preserves the native option ID:

```json
{
  "outcome": "selected",
  "option_id": "allow-once"
}
```

Use the outcome supported by the pending request; denying/cancelling remains
fail-closed.
An ACP `done` event with `stop_reason: permission_required` ends the run.
Pending requests expire with this stream and cannot resume in a new turn.

## ACP Runtime Diagnostics

```text
GET    /admin/acp/runtime
GET    /admin/acp/runtime/inflight
DELETE /admin/acp/runtime/agents/{agent_id}/threads/{thread_id}
```

Use the instance’s scoped `thread_id` from the runtime overview for pool
recovery. The gateway namespaces the original client thread name by route
and VirtualKey. Thread close stops every pooled instance for that Agent and
scoped thread. Use run cancellation to stop one turn.

## CLI Equivalents

```bash
./agwctl agent get <agent-id>
./agwctl agent-route get <agent-route-id>
./agwctl agent capabilities <agent-id>
./agwctl agent runs <agent-id>
./agwctl agent cancel <agent-id> <run-id> --mode force
./agwctl agent permissions <agent-id>
./agwctl agent decide <agent-id> <request-id> --outcome selected --option-id <option-id>
./agwctl agent sessions <agent-id> [--cwd <cwd>] [--cursor <cursor>]
./agwctl agent transcript <agent-id> <session-id> [--cwd <cwd>]
./agwctl acp-runtime get
./agwctl acp-runtime inflight
./agwctl acp-runtime close-thread <agent-id> <thread-id>
```

Agent definitions and AgentRoutes are created or updated through bundle apply,
or through `/admin/agents` and `/admin/agents/routes`.
