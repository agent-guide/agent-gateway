# Admin API Reference

All endpoints below are under the path where `agent_gateway_admin` is mounted. The Admin API does not implement login or sessions; protect this mount with Caddy `basic_auth`, mTLS, a reverse proxy authenticator, or the standalone daemon's `--admin-basic-auth-hash` wrapper.

All routes read and check the complete body before dispatch, up to 4,194,304
received bytes. Oversize requests (including chunked bodies and trailing bytes)
return HTTP 413 with `{"error":"request body exceeds 4194304 bytes"}`. Compressed
bodies return HTTP 415. Bundle apply sends one resource per request, so this limit
applies to each resource. Panic responses use generic JSON HTTP 500 errors.

Linked modules may contribute routes only under
`/admin/extensions/<module_id>/...`. Module roots remain envelope CRUD, and all
other Community prefixes are reserved. Contributions share the authentication
mount, CORS and body policy. Unconfigured module resources return HTTP 503 with
`extension_unavailable`. Module readiness is included in `/admin/health`.

## Manifest and extension configuration

- `GET /admin/manifest`: deterministic linked runtime manifest.
- `GET /admin/extensions`: persisted envelope list in `items`.
- `GET /admin/extensions/{module_id}`: one reference-preserving envelope.
- `PUT /admin/extensions/{module_id}`: strict envelope body with matching
  `module_id`, `schema_version` and module-owned `config`; returns the committed
  envelope.
- `DELETE /admin/extensions/{module_id}`: deletes persisted configuration and
  returns `status: deleted` and `id`.

Extensions are owned solely by ConfigStore; configure them through this API or
Bundle apply. Static extension configuration is unsupported. Envelopes contain no
`source` ownership field. Missing envelopes return 404. Unknown
module/schema or invalid config errors return bounded 400 diagnostics. Missing
or cyclic dependencies return 409; preparation, secret resolution, persistence
or lifecycle unavailability returns 503. Rejected writes retain the active
generation. Secret values never appear in these envelope responses.

## Health

- `GET /admin/health`

## Configuration mutation recovery

Agent and Provider mutation status endpoints return `id` and optional
`pending_mutation` metadata: operation/resource identity, action, state,
start time, and recovery retry timing. `verifying` or `pending_recovery` blocks
new execution and conflicting writes with 503. Corresponding recovery POSTs
return `id` and `status: recovered` after verifying persisted facts; they never
repeat resource writes. Failed recovery backs off 1–30 seconds and supplies
`Retry-After`. Operation metadata is process-local. See the
[recovery guide](../guides/configuration-mutation-recovery.md).

## Providers

- `GET /admin/llm/provider_types`
- `GET /admin/llm/api_handler_types`
- `GET /admin/llm/providers`
- `POST /admin/llm/providers`
- `GET /admin/llm/providers/{id}`
- `PUT /admin/llm/providers/{id}`
- `POST /admin/llm/providers/{id}/enable`
- `POST /admin/llm/providers/{id}/disable`
- `DELETE /admin/llm/providers/{id}`
- `GET /admin/llm/providers/{id}/mutation`
- `POST /admin/llm/providers/{id}/recover`

Create a provider:

```bash
curl -u admin:your-password -X POST http://localhost:8019/admin/llm/providers \
  -H 'Content-Type: application/json' \
  -d '{
    "id": "openrouter-main",
    "provider_type": "openrouter",
    "api_key": "sk-or-...",
    "base_url": "https://openrouter.ai/api/v1",
    "default_model": "openai/gpt-4o-mini",
    "network": {
      "request_timeout_seconds": 120,
      "max_retries": 3,
      "max_idle_connections": 100,
      "max_idle_connections_per_host": 20,
      "idle_keep_alive_timeout_seconds": 90
    }
  }'
```

Provider notes:

- `id` and `provider_type` are required
- `created_at` and `updated_at` are server-managed fields

## LLM Routes

- `GET /admin/llm/routes`
- `POST /admin/llm/routes`
- `GET /admin/llm/routes/{id}`
- `PUT /admin/llm/routes/{id}`
- `POST /admin/llm/routes/{id}/enable`
- `POST /admin/llm/routes/{id}/disable`
- `DELETE /admin/llm/routes/{id}`

Create a route:

```bash
curl -u admin:your-password -X POST http://localhost:8019/admin/llm/routes \
  -H 'Content-Type: application/json' \
  -d '{
    "id": "chat-prod",
    "protocol": "openai",
    "match_policy": {
      "path_prefix": "/",
      "methods": ["POST"]
    },
    "target_policy": {
      "type": "models",
      "default_model": "openai/gpt-4.1",
      "model_targets": [{"name":"openai/gpt-4.1","kind":"provider-model","provider_id":"openrouter-main","upstream_model":"openai/gpt-4.1"}]
    },
    "auth_policy": {
      "require_virtual_key": true
    }
  }'
```

Route notes:

- LLM route writes reject unknown fields, including misspelled match, auth and target policy fields. Use `match_policy`, never `match`.

- `protocol` and `target_policy` are required
- `created_at` and `updated_at` are server-managed fields
- register each referenced ProviderModel or LogicalModel before creating the route
- all LLM routes use explicit `model_targets`; Provider-only targets are rejected
- static configuration supports the same reference shapes, with static model definitions read-only through Admin

## VirtualKeys

- `GET /admin/virtual_keys`
- `POST /admin/virtual_keys`
- `GET /admin/virtual_keys/{id}`
- `PUT /admin/virtual_keys/{id}`
- `POST /admin/virtual_keys/{id}/enable`
- `POST /admin/virtual_keys/{id}/disable`
- `DELETE /admin/virtual_keys/{id}`

Create a VirtualKey:

```bash
curl -X POST http://localhost:8019/admin/virtual_keys \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "id": "demo-key",
    "tag": "demo-user",
    "allowed_route_ids": ["chat-prod"],
    "rate_limits": {
      "llm": {"requests_per_minute": 60, "burst": 10}
    }
  }'
```

Example response:

```json
{
  "id": "demo-key",
  "key": "vk-...",
  "tag": "demo-user",
  "allowed_route_ids": ["chat-prod"],
  "created_at": "2026-05-13T03:00:00Z",
  "updated_at": "2026-05-13T03:00:00Z",
  "source": "store",
  "read_only": false
}
```

VirtualKey notes:

- `id` is the stable management identifier
- `key` is the bearer credential value clients must send on requests
- `created_at` and `updated_at` are server-managed fields
- optional `rate_limits.llm`, `rate_limits.mcp`, and `rate_limits.agent` entries
  enforce request token buckets through the selected backend (local memory by
  default); both values must be greater than zero
- `agent` applies to unified Agent ingress, including ACP, builtin and HTTP/A2A; omitted entries are
  unlimited
- exceeded requests return `429 Too Many Requests` and rounded-up `Retry-After`
- backend failure/timeout returns bounded `503 {"error":"limiter_unavailable"}`;
  explicit `failure_mode: open` permits degraded admission; cancellation never does
- configure the linked backend with schema-1 extension
  `online.agentguide.community.limiter`: `backend_module_id`, `backend_type`,
  `timeout_ms` (1–1000; default 100), `failure_mode` (`closed` default or `open`);
  `{}` selects Community memory. An external backend must also be configured
- unchanged dimensions retain tokens; changed policies or backend switches reset
  without transfer. Events report `state_reset`; admission is never retried
- `GET /admin/metrics/prometheus` includes `agentgateway_limiter_admissions_total`
  with `dimension`, `outcome` and bounded `backend_type` labels

## Upstream Credentials

- `GET /admin/credentials`
- `POST /admin/credentials`
- `GET /admin/credentials/{credential_id}`
- `PUT /admin/credentials/{credential_id}`
- `DELETE /admin/credentials/{credential_id}`

Create an API-key credential:

```bash
curl -X POST http://localhost:8019/admin/credentials \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "provider_id": "openai-main",
    "label": "primary",
    "attributes": {
      "api_key": "sk-...",
      "base_url": "https://api.openai.com/v1",
      "priority": "10"
    }
  }'
```

Credential notes:

- `created_at` and `updated_at` are server-managed response fields
- do not send them in `POST` or `PUT` bodies

## Models

- `GET /admin/llm/models/providers/{provider_id}/discovered`
- `POST /admin/llm/models/providers/{provider_id}/refresh`
- `GET|POST /admin/llm/models/provider`
- `GET|PUT|DELETE /admin/llm/models/provider/{provider_id}/{upstream_model}`
- `GET|POST /admin/llm/models/logical`
- `GET|PUT|DELETE /admin/llm/models/logical/{id}`

ProviderModels are concrete model bindings. LogicalModels independently own
candidates, strategy and fallback. Routes expose explicit references using
`type: models`; no scheduling policy is embedded in routes. Body/path identities
must agree. Referenced models cannot be deleted (409), including disabled references.
See [model configuration](../guides/logical-model-routing.md).

## External OAuth Authentication

The Gateway does not expose `/admin/cliauth/...` endpoints. Use the separate
`agw-auth` tool for interactive login; it writes the resulting
`oauth_token` through `/admin/credentials`. When required, the Gateway
delegates request-time token refresh back to the external `agw-auth` command.

## MCP Admin Families

Implemented MCP admin families include:

- MCP services
- MCP routes
- MCP discovery and execution endpoints
- MCP dispatcher runtime inspection endpoints

## Agents And AgentRoutes

- `GET|POST /admin/agents`
- `GET|PUT|DELETE /admin/agents/{id}`
- `GET /admin/agents/{id}/mutation`
- `POST /admin/agents/{id}/recover`
- `GET|POST /admin/agents/routes`
- `GET|PUT|DELETE /admin/agents/routes/{id}`
- `GET /admin/agents/{id}/workspace`
- `GET /admin/agents/{id}/activity`
- `GET /admin/agents/{id}/usage`
- `GET /admin/agents/{id}/interactions`
- `GET|PUT /admin/agents/{id}/resources`
- `GET /admin/agents/{id}/health`
- `GET /admin/agents/{id}/capabilities`
- `GET /admin/agents/{id}/runs`
- `DELETE /admin/agents/{id}/runs/{run_id}`
- `GET /admin/agents/{id}/permissions`
- `POST /admin/agents/{id}/permissions/{request_id}`
- `GET /admin/agents/{id}/sessions`
- `GET /admin/agents/{id}/sessions/{session_id}/transcript`

An Agent owns its execution config under `runtime`; an AgentRoute targets its
stable `agent_id`. The old ACP service/route and builtin route Admin families
are removed. Delete targeting AgentRoutes before deleting an Agent.

## ACP Runtime Admin

- `GET /admin/acp/runtime`
- `GET /admin/acp/runtime/inflight`
- `DELETE /admin/acp/runtime/agents/{agent_id}/threads/{thread_id}`

ACP sessions, transcripts, runs, and permissions use the common Agent
endpoints. Consumer-facing session endpoints resolve through the matched
`/<agent-route>/sessions` and
`/<agent-route>/sessions/{session_id}/transcript` paths.

## Builtin Runtime Admin

- `GET /admin/builtin/runtime`
- `GET /admin/builtin/runtime/inflight`

`GET /admin/builtin/runtime` reports the ADK host state: per-agent
materializations, pending interactive tool permissions, and in-flight turns.
`GET /admin/builtin/runtime/inflight` lists the running turns (agent id,
session id, operation, topology kind, started at).
Logical run cancellation and permission decisions use the common Agent
endpoints. The builtin runtime family is diagnostic only; it does not expose a
second session-keyed control operation.

## Metrics

- `GET /admin/metrics`
- `GET /admin/metrics/prometheus`
- `GET /admin/metrics/llm/events`
- `GET /admin/metrics/llm/timeseries`
- `GET /admin/metrics/llm/breakdown`
- `GET /admin/metrics/mcp/events`
- `GET /admin/metrics/mcp/timeseries`
- `GET /admin/metrics/mcp/breakdown`
- `GET /admin/metrics/mcp/tools/summary`
- `GET /admin/metrics/acp/events`
- `GET /admin/metrics/acp/timeseries`
- `GET /admin/metrics/acp/breakdown`
- `GET /admin/metrics/acp/summary`
- `GET /admin/metrics/interactions`
- `GET /admin/metrics/interactions/timeseries`
- `GET /admin/metrics/interactions/summary`

Metrics are backed by SQLite usage event tables when the sqlite config store
backend is active. `GET /admin/metrics` returns per-kind summaries plus a
`pipeline` object with `dropped_events` and `write_failures` counters.
`GET /admin/metrics/prometheus` renders an O(1) in-process counter snapshot in
Prometheus text exposition format (request/failure/token totals by kind plus the
pipeline health counters); point an external Prometheus scrape at it (behind the
admin auth boundary) for trends, aggregation, and alerting. Event listing
endpoints support `from`, `to`, `limit`, `success`, and family-specific filters
such as route, provider/service, model, method, tool, operation, thread,
session, and trace identifiers. Aggregate endpoints support `from`, `to`,
`limit`, `group_by`, and endpoint-specific filters. The LLM, MCP, and ACP
`timeseries` and `breakdown` endpoints share the same shape; each accepts its
protocol's `group_by` dimensions and filter keys (LLM:
`route_id`/`provider_id`/`virtual_key_id`/`upstream_model`/`llm_api`; MCP:
`route_id`/`service_id`/`virtual_key_id`/`method`/`tool_name`/`result_status`;
ACP: `route_id`/`route_protocol`/`virtual_key_id`/`launcher_id`/`operation`).

All ACP metrics endpoints accept a `launcher_id` filter. Use
`group_by=launcher_id` on `timeseries`, `breakdown`, and `summary` to
aggregate across Agents by launcher. Each ACP event exposes `launcher_id`,
which records the launcher's ID at the time of the operation when available.
The ID matches `items[].id` in `GET /admin/acp/launchers`.

### ACP launcher configuration

- `GET /admin/acp/launchers` returns all registered launchers in `items`,
  sorted by `id`. Each item has `id`, `command`, optional `args`, optional
  `cwd_flag`, and a boolean `is_custom`. The built-in `codex` and `opencode`
  have `is_custom: false`; deployment-defined launchers have `is_custom: true`.
- `POST /admin/acp/launchers` accepts one definition with `id`, `command`,
  optional `args`, and optional `cwd_flag`. It returns an `action` of
  `create`, `update`, or `skip`. The IDs `codex` and `opencode` are reserved.

Both endpoints inherit the Admin mount's authentication. Launcher definitions
select the process the gateway will start for referencing Agents.
For ACP events, `route_protocol=at` selects new Agent Turn Protocol events,
`route_protocol=agent` selects historical turn events recorded under the old
value, and `route_protocol=admin` selects audit spans from `/admin/acp`.

The LLM/MCP/ACP `breakdown`, `timeseries`, and `events` endpoints — and
`interactions`/`interactions/{summary,timeseries}` — also accept an `agent_id` filter. Unlike a
plain column filter, `agent_id` resolves the agent server-side and scopes results
by its full attribution — the durable `agent_id` tag **OR** the resource routes
the agent currently owns — matching `GET /admin/agents/{id}/usage`. This lets
untagged-but-mappable events (pre-tag history, or events written before a
resource route was assigned to the agent) still surface, so an `agent_id`-filtered
read is a strict superset of the per-agent rollup. An unknown `agent_id` returns
`404`. The durable-tag arm is indexed by `(agent_id, started_at)`.

`GET /admin/metrics/interactions` is the cross-protocol call-chain view (LLM +
MCP + ACP spans unified by `trace_id`/`span_id`/`parent_span_id`). Beyond the
common `from`/`to`/`limit`/`success`, it filters by `route_kind`,
`route_protocol`, `route_id`, `virtual_key_id`, `service_id`, `session_id`,
`trace_id`, `parent_span_id`, and `agent_depth`, plus the `agent_id` attribution
filter described above — pass `agent_id` to scope the whole call chain to a single
agent server-side. The durable `agent_id` tag, when present, is surfaced per span
in the response.
`GET /admin/metrics/interactions/timeseries` buckets the unified interaction
projection and supports grouping by route kind/protocol/id, Virtual Key or
runtime type, with service/session/run filters. It is the complete Agent trend source because it combines ACP,
builtin and A2A-backed HTTP Agent event tables; the ACP-specific timeseries does
not represent the other Agent runtimes.
Timeseries supports `bucket=minute|hour|day` (plural and short forms such as
`minutes`/`min`/`m` are also accepted, as are Grafana-style durations such as
`3h`/`5m`/`30s`/`1d`; empty defaults to `hour`). `mcp/tools/summary` and
`acp/summary` remain as fixed-grouping convenience views. Usage-event retention is configured through the Caddyfile
`metrics` block or the `agwd` `--metrics-retention-days` flag and is enforced at
startup and by a periodic background janitor.

## Agents

- `GET /admin/agents`
- `POST /admin/agents`
- `GET /admin/agents/{id}`
- `PUT /admin/agents/{id}`
- `DELETE /admin/agents/{id}`
- `GET /admin/agents/{id}/mutation`
- `POST /admin/agents/{id}/recover`
- `GET /admin/agents/{id}/workspace`
- `GET /admin/agents/{id}/activity`
- `GET /admin/agents/{id}/usage`
- `GET /admin/agents/{id}/interactions`
- `GET /admin/agents/{id}/resources`
- `PUT /admin/agents/{id}/resources`
- `GET /admin/agents/{id}/health`
- `GET /admin/agents/{id}/capabilities`
- `GET /admin/agents/{id}/runs`
- `DELETE /admin/agents/{id}/runs/{run_id}?mode=force|graceful`
- `GET /admin/agents/{id}/permissions`
- `POST /admin/agents/{id}/permissions/{request_id}`
- `GET /admin/agents/{id}/sessions`
- `GET /admin/agents/{id}/sessions/{session_id}/transcript`

`GET /admin/agents/{id}/usage` accepts `from`, `to`, and `bucket` and
returns `llm`, `timeseries.llm`, `mcp`, `acp`, and `builtin` groups when historical
queries are available. `builtin` groups by `operation` (`turn` or `resume`) and
includes request/turn, success/failure counts and average latency in milliseconds;
permission-expiry diagnostics are excluded. Builtin model tokens are included in
`llm`, attributed to the executing Agent, including calls through custom factory
dependencies.

Agents are first-class management objects that bind an operator-facing identity
to one runtime backend. Managed local Agents own ACP runtime config directly;
builtin Agents are materialized in process.
Agent list/get/create/update views include `runtime_status` and `capabilities`.
`capabilities.executable=false` together with
`runtime_status.state=not_executable` means the Agent and AgentRoute may exist
but `POST /turn` will return `501 runtime_not_executable`; it is not a route
matcher or VirtualKey authentication failure.
Pending permission responses contain runtime-neutral identity, expiry,
resume-mode, allowlisted action id/display-name fields, and exact ACP option
id/kind/display-name fields. They never expose
native ACP payloads, builtin checkpoints, tool arguments, transcripts, or
trace-link state.
The unified Agent management plane is independent of the `kind=agent` data
plane: data-plane requests still authenticate through VirtualKeys and route
policy. Agent usage and activity views prefer durable `agent_id` attribution
and fall back to the agent's owned routes and ACP runtime service for older or
untagged events.

Run cancellation returns `503 Service Unavailable` with `Retry-After: 1` when
the selected runtime reports `backend_unavailable` during a retryable binding
window. This includes an ACP run whose live protocol session is not bound yet
and an HTTP Agent run whose upstream task ID is not known yet. The run remains
active, so the same exact-run cancellation request can be retried.

## Stubbed Families

These families still contain `501 Not Implemented` endpoints:

- memory

## Caddy Integration Notes

The gateway admin handler does not expose Caddy server management endpoints.

- if you need `/admin/caddy/*` operations for a Caddy-managed deployment, run the standalone `caddymgr` service and point the Web UI at that service
- `agwctl caddy ...` talks to the Caddy admin API directly and does not use the gateway Admin API route table

## Related Docs

- [../guides/admin-auth.md](../guides/admin-auth.md)
- [runtime-modes.md](runtime-modes.md)
- [caddyfile-reference.md](caddyfile-reference.md)
