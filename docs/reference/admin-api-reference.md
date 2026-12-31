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
- configure each referenced Provider or LogicalModel before creating the route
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

- `id` is the stable management identifier. Creating a duplicate returns
  HTTP 409 and preserves the existing bearer. Reading, replacing, deleting,
  enabling or disabling a missing VirtualKey returns HTTP 404.
- `key` is the bearer credential value clients must send on requests
- POST and PUT require a JSON object. A null body, unknown field or repeated
  field (including case variants) returns HTTP 400 and leaves grants unchanged.
- `created_at` and `updated_at` are server-managed fields
- `allowed_route_ids` grants access to existing LLM, MCP or Agent routes,
  including static and disabled definitions. A disabled route retains its
  grants. Unknown IDs on grant writes return HTTP 400.
- Omitting `allowed_route_ids` or supplying an empty list normally permits all
  routes. Deleting a route removes only its ID. A key losing its last grant
  is retained with `disabled: true` and `route_grant_required: true`.
  Recreating the route ID does not restore access.
- For a key in this state, `POST /admin/virtual_keys/{id}/enable` and an
  unrestricted enabling PUT return HTTP 400. A full PUT must supply a nonempty
  `allowed_route_ids` list to clear the restriction. The same PUT may enable
  the key. Omitting or clearing the marker alone cannot remove it.
- If a route deletion loses the commit acknowledgement and verification is
  unavailable, the gateway returns HTTP 503 and withdraws the route from its
  serving snapshot. Restore storage access and reload the gateway to reconcile
  the route and key state before making further changes.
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

Discovery returns upstream model bindings and `capability_source` values
(`model` or `provider_defaults`). The `/provider` collection manages optional
ProviderModel policies. Concrete route targets and LogicalModel candidates can
reference a Provider and upstream model directly. LogicalModels independently own
candidates, strategy and fallback. Each candidate may set `capability_overrides`
for individual fields. Unknown fields in the override object are rejected.
Routes expose explicit references using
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

- `/admin/connectors` for managed Connectors and MCP discovery and execution
- `/admin/mcp/routes` for MCP ingress route configuration
- `/admin/mcp/runtime` for MCP dispatcher runtime inspection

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

`GET /admin/agents/{id}/interactions` applies the event filters from
`GET /admin/metrics/interactions`, including `permission_request_id`, to the
Agent identified in the path.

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

The Prometheus endpoint exposes ACP process gauges with prefix
`agentgateway_acp_`. `instances` is the sum of `instances_active`,
`instances_idle`, `instances_starting`, `instances_reading` and
`instances_closing`. Compare it with `max_total_instances`. The counters
`capacity_rejections_total` and `initialize_failures_total` count admission
failures and failed ACP initialize exchanges since this gateway started.
These metrics have no Agent, thread or session labels.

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

A builtin permission round has one `request_id` and a distinct `action_id`
for each pending call. The model's `call_id` is for correlation only.
Submit an Admin decision as a JSON object. A null body or unknown or
duplicate field returns HTTP 400 and leaves the request open for correction.
An accepted Admin decision sets `resume_required` to true. The original
caller resumes on the same AgentRoute using `permission.request_id` alone.
The original expiry applies until the resume is claimed. The Host diagnostic
view includes checkpoints awaiting resume after an Admin decision.

## Metrics

- `GET /admin/metrics`
- `GET /admin/metrics/prometheus`
- `GET /admin/metrics/llm/events`
- `GET /admin/metrics/llm/timeseries`
- `GET /admin/metrics/llm/breakdown`
- `GET /admin/metrics/mcp/events`
- `GET /admin/metrics/mcp/timeseries`
- `GET /admin/metrics/mcp/breakdown`
- `GET /admin/metrics/acp/events`
- `GET /admin/metrics/acp/timeseries`
- `GET /admin/metrics/acp/breakdown`
- `GET /admin/metrics/interactions`
- `GET /admin/metrics/interactions/timeseries`
- `GET /admin/metrics/interactions/summary`

Metrics are backed by SQLite usage event tables when the sqlite config store
backend is active. `GET /admin/metrics` returns per-kind summaries plus a
`pipeline` object with `dropped_events` and `write_failures` counters.
`GET /admin/metrics/prometheus` renders in-process usage counters, pipeline
health, limiter counters and ACP pool statistics in Prometheus text format.
The usage snapshot takes constant time. ACP gauges scan the current pool.
Scrape the endpoint behind the Admin authentication boundary. Event listing
endpoints support `from`, `to`, `limit`, `success`, and family-specific filters
such as route, provider/service, model, method, tool, operation, thread,
session, and trace identifiers. Aggregate endpoints support `from`, `to`,
`limit`, `group_by`, and endpoint-specific filters. The LLM, MCP, and ACP
`timeseries` and `breakdown` endpoints share the same shape; each accepts its
protocol's `group_by` dimensions and filter keys (LLM:
`route_id`/`provider_id`/`virtual_key_id`/`upstream_model`/`llm_api`; MCP:
`route_id`/`service_id`/`virtual_key_id`/`method`/`tool_name`/`result_status`;
ACP: `route_id`/`route_protocol`/`virtual_key_id`/`launcher_id`/`operation`).

ACP event, timeseries, and breakdown queries accept a `launcher_id` filter. Use
`group_by=launcher_id` on `timeseries` and `breakdown` to
aggregate across Agents by launcher. Each ACP event exposes `launcher_id`,
which records the launcher's ID at the time of the operation when available.
`GET /admin/acp/launchers` lists the IDs of currently registered launchers.
For ACP events, `route_protocol=at` selects Agent Turn Protocol events,
`route_protocol=agent` selects historical turn events recorded under the old
value, and `route_protocol=admin` selects audit spans from `/admin/acp`.

The LLM, MCP, ACP, and unified interaction queries accept an `agent_id` filter.
It selects events carrying that Agent's durable `agent_id` tag and untagged MCP
events on its configured MCP resource routes. The same attribution applies to
`GET /admin/agents/{id}/usage`. An unknown `agent_id` returns `404`.
The durable-tag lookup is indexed by `(agent_id, started_at)`.

`GET /admin/metrics/interactions` returns a unified list of LLM, MCP, ACP,
builtin, and A2A events. Use `trace_id`, `span_id`, and `parent_span_id` to
reconstruct a call chain.
In addition to `from`, `to`, `limit`, `success`, and `agent_id`, it filters
by `route_kind`, `route_protocol`, `route_id`, `virtual_key_id`, `service_id`,
`session_id`, `trace_id`, `parent_span_id`, `agent_depth`, and
`permission_request_id`. The `service_id` filter selects MCP connector events,
and `permission_request_id` selects matching ACP and builtin events.
Each event includes its recorded `agent_id` when available.
`GET /admin/metrics/interactions/timeseries` buckets the unified interaction
projection and supports grouping by route kind/protocol/id, Virtual Key or
runtime type, with service/session/run filters. It is the complete Agent trend source because it combines ACP,
builtin and A2A-backed HTTP Agent event tables; the ACP-specific timeseries does
not represent the other Agent runtimes.
Timeseries supports `bucket=minute|hour|day` (plural and short forms such as
`minutes`/`min`/`m` are also accepted, as are Grafana-style durations such as
`3h`/`5m`/`30s`/`1d`; empty defaults to `hour`). Usage-event retention is configured through the Caddyfile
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

Agent create and replacement requests require a JSON object. Unknown and
repeated fields, including case variants, return HTTP 400. Omit response-only
`source`, `pending_mutation`, `runtime_status` and `capabilities` from the definition.

`PUT /admin/agents/{id}/resources` replaces both `routes` and `resources`.
Omitting either clears that group of references. A null body, unknown fields
or duplicate field names (including case variants) return HTTP 400 and leave
both groups unchanged.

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
policy. Agent usage and activity views use the recorded `agent_id` and also
include untagged MCP events on the Agent's configured MCP resource routes.

Run cancellation returns `503 Service Unavailable` with `Retry-After: 1` when
the selected runtime reports `backend_unavailable` during a retryable binding
window. This includes an ACP run whose live protocol session is not bound yet
and an HTTP Agent run whose upstream task ID is not known yet. The run remains
active, so the same exact-run cancellation request can be retried.

## Caddy Integration Notes

The gateway admin handler does not expose Caddy server management endpoints.

- if you need `/admin/caddy/*` operations for a Caddy-managed deployment, run the standalone `caddymgr` service and point the Web UI at that service
- `agwctl caddy ...` talks to the Caddy admin API directly and does not use the gateway Admin API route table

## Related Docs

- [../guides/admin-auth.md](../guides/admin-auth.md)
- [runtime-modes.md](runtime-modes.md)
- [caddyfile-reference.md](caddyfile-reference.md)
