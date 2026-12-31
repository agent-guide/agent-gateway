# Upgrade guide

Read every section between the installed version and the target version. Back
up the SQLite store and retain the current binaries or image digest before
starting a new release. Run recovery commands from the checkout for the
version you are installing. For a direct upgrade to a build with ACP launchers,
use the ACP launcher recovery commands below to prepare the database, and consult
the older sections for changes to source configuration and integrations.

## Upgrading ACP pools and Agent definitions

When upgrading from v0.8.0-preview.4, finish active turns and approvals,
stop the gateway and take a consistent SQLite backup. Before restarting,
use the new version's [offline inspection tool](architecture-config-recovery.md)
to check the database and any static configuration together. Replace invalid
Agent records and correct their source Bundles. Unknown fields and repeated
names, including case variants, can prevent startup.

- Review the [ACP pool defaults](../reference/acp-technical-spec.md#acp-process-pool).
  Allow for 12 writers per Agent and 32 slots per gateway by default.
  Temporary readers also use gateway slots. Configure host limits in the
  single global `agent_gateway` block or with the `agwd --acp-*` flags.
- Earlier versions could omit a zero `runtime.acp.idle_ttl` when saving an
  Agent. Missing values now inherit the host timeout, which defaults to 60
  seconds. To disable idle expiry, explicitly set `idle_ttl: 0` on the updated
  gateway. Positive Agent values use nanoseconds. Keep the returned
  `session_id` to resume after expiry on adapters that support `session/load`.
- Remove response-only fields such as `source`, `runtime_status` and
  `capabilities` before sending an Agent definition back to Admin.
  When calling `PUT /admin/agents/{id}/resources`, include both `routes` and
  `resources` to retain both groups. Omitting either clears that group.

## Upgrading VirtualKey route grants

There is no schema migration or automatic cleanup of historical grants.
Create routes before granting access to their IDs. Before reusing an ID
deleted by an older gateway, [check for and repair stale grants](architecture-config-recovery.md#repair-virtualkey-route-grants).
The new gateway removes grants when a stored route is deleted. A VirtualKey
that loses its last grant is disabled with `route_grant_required: true`.
Earlier binaries ignore this field and can enable such a key with access to
all routes. Keep these keys disabled during rollback and explicitly assign
a restricted allowlist before enabling them.

## Upgrading Agent Route protocols and HTTP APIs

Set `protocol: at` in AgentRoute Admin requests and Bundles applied online,
or omit `protocol` to use the default. Keep `kind: agent` and the `agent`
dispatcher setting. New writes with `protocol: agent` fail validation.

During startup, SQLite route store registration updates `protocol` from
`agent` to `at` in stored AgentRoute configuration. Route IDs, match policies,
and timestamps are preserved. Historical usage records keep their recorded
protocol value. Follow the backup steps below before starting the new gateway.

Update MCP tool summaries to
`/admin/metrics/mcp/breakdown?group_by=tool_name&order_by=request_count`.
Add `method=tools/call` to restrict the report to tool calls. The breakdown
also returns `tools_call_count`.
Update ACP summaries to `/admin/metrics/acp/breakdown` with an explicit
`group_by`. In unified interaction queries, `service_id` now filters MCP
connectors. Use `agent_id` for ACP interaction history with confirmed Agent
attribution. The old summary URLs and the Memory placeholders return `404`.
The OpenAI dispatcher accepts Chat Completions, Responses, and Models paths.

## Upgrading model routes

Existing upstream route bindings and LogicalModel candidates can keep their IDs
and names. The gateway still honors configured ProviderModel policies, including
enablement and custom credential scopes. New bindings can use discovery without
a policy. For a new LogicalModel, put capability overrides on the candidate.
After publishing a binding that depends on discovered capabilities, use the
Provider discovery endpoint to confirm its capabilities before sending requests
that require streaming, tools or vision.

## Upgrading the SQLite usage schema

Stop every process using the database and take a consistent SQLite backup before
opening it with the new binary. `agw validate --config ...` also opens the
database and can run migrations and usage retention cleanup. Point validation
at a database copy when checking an upgrade.

Both server hosts rename `acp_usage_events.agent_type` to `launcher_id`,
preserving stored values, and remove the ACP `service_id`
column and index when the column contains only nulls or empty strings. The
hosts also remove unused MCP policy columns when they contain only nulls or
empty strings. Startup logs the names of any populated legacy columns it
leaves in place. The Admin event API uses the new schema after startup.
If a SQLite dependency such as a reporting view blocks dropping an empty
column, the gateway logs the affected column and continues cleaning up the
other empty columns. Usage collection and queries continue with `launcher_id`.

The launcher rename itself is required for SQLite usage collection and queries.
If the gateway logs `migrate ACP launcher column` because a dependent reporting
view uses the old column name, revise the affected views while the gateway is
stopped. For example, an inner view can expose `agent_type AS agent_type`
explicitly when an outer view relies on that name. SQLite can then rename the
source column to `launcher_id` while keeping the view's output name. Start the
gateway again to retry the rename.

To roll back, stop the new binaries and restore the pre-upgrade SQLite backup
with the previous binaries and configuration. Restore the backup in a clean
location so SQLite creates fresh `-wal` and `-shm` files when needed.

If you want to archive or backfill historical ACP service IDs, run the offline
tool before the first startup while all services are stopped. Startup also
applies your configured usage retention period, which can remove historical
events. To prepare mappings, query the backup for the historical event IDs.

```sql
SELECT event_id, service_id, started_at
FROM acp_usage_events
WHERE service_id <> '';
```

Create a JSON object mapping event IDs to Agent IDs for events whose owner you
can confirm. Supply an unused backup path when running the command.

```sh
scripts/repair-architecture-config --db /absolute/path/configstore.db \
  --prepare-acp-usage --backup /absolute/path/configstore.before-acp-usage.db \
  --acp-usage-agent-map /absolute/path/event-agents.json
```

The tool archives the complete original database, applies confirmed bindings,
and reads them back before committing. It preserves existing Agent IDs and
leaves unresolved events as recorded. A conflict or failed verification rolls
back changes to the source database. The archive retains the original service
IDs by event ID. Omit `--acp-usage-agent-map` to archive without backfilling
Agent IDs. At the next startup, the gateway attempts to drop the cleared
column. Older configuration formats still follow the relevant sections below.

## Upgrading from v0.8.0-preview.1 to a build with ACP launchers

Use the target source checkout to inspect and prepare the database before
starting the new gateway.

1. Update the Agent definitions in source Bundles to use
   `runtime.acp.launcher`. Move built-in adapter arguments to `runtime.acp.args`.
   For custom executables, define deployment launchers and point the affected
   Agents at their IDs. Online Bundles use `acpLaunchers`. Existing Agents that
   need a custom launcher at startup need a SQLite repair batch.
2. Export and review the SQLite changes with
   `scripts/repair-architecture-config --db /absolute/path/gateway.db --export-repairs ./repairs.json`.
   The exporter can convert stored Agents that use built-in adapters. Supply
   explicit operations for custom executables and reserved-name overrides.
   If upgrading directly from an older release with an `mcp_services` table,
   include `--convert-connectors` to stage Connector and Agent repairs together.
   Include the complete static configuration when applicable.
3. Stop every service using the database. Apply the reviewed batch with
   `--repair ./repairs.json` and an unused `--backup` path. Use the same static
   configuration and include `--convert-connectors` when the export used it.
   Recheck the database before starting the target binaries.
4. Update ACP metrics queries to use `launcher_id`. Go integrations that use
   ACP or MCP runtime types must update their imports and adopt the current
   types before rebuilding. See the
   [ACP reference](../reference/acp-technical-spec.md),
   [offline recovery guide](architecture-config-recovery.md), and
   [MCP architecture](../architecture/mcp-architecture.md).

## Upgrading to v0.8.0-preview.1

This upgrade changes MCP services to Connectors and extracts LogicalModels
from LLM routes. Prepare changes with the target source checkout and the
[offline recovery guide](architecture-config-recovery.md). Keep a consistent
backup and the previous binary/image plus static files; rollback requires
restoring them together.

1. Stop every server and store-opening CLI using the database. A legacy
   `mcp_services` table prevents normal startup; the conversion must run before
   the new server or CLI opens the store. Inspect the complete database and
   static configuration with `scripts/repair-architecture-config`.
2. With the `v0.8.0-preview.1` checkout, convert the legacy MCP service layout
   using `--convert-connectors`, `--service-stopped` and an unused `--backup`
   path. The preview.1 converter accepts SQLite input only. Update source Bundles to
   `connectors`, nested MCP connection settings and Connector references;
   replace `/admin/mcp/services` integrations with `/admin/connectors`.
   Conversion preserves IDs and stored references. Connector definitions are
   dynamic resources; static definitions are rejected.
3. Rename Bundle `managedModels` to `providerModels`, define independent
   `logicalModels`, and expose explicit references in LLM `model_targets`.
   Prepare explicit `extract-models` operations for persisted inline logical
   targets.
   For Provider-only targets, use `convert-target` with an explicit
   `data.models` allowlist. ProviderModel routes use one Provider and real
   upstream model names; aliases and cross-provider selection require
   LogicalModels. Apply repairs with all applicable static configuration.
   A database that needs both Connector layout conversion and model repairs
   requires a newer target version with support for combined repairs. Follow
   that version's release notes and recovery guide.
4. Inspect again until the tool reports an empty array with exit code zero.
   Update Caddyfile/static inputs, automation and Bundle sources to match.
   Start the target version and check all three manifests for
   `0.8.0-preview.1`, health, route-visible models and tool execution.
5. If rollback is needed, stop the preview and restore the original database
   and static files with the retained binaries/image. Restore SQLite without
   stale `-wal`/`-shm` companions.

Update CLI scripts from `agwctl mcp-service` to `agwctl connector`, and use
`agwctl model provider` or `agwctl model logical` for model inventory. Admin
model integrations use `/admin/llm/models/provider` and
`/admin/llm/models/logical` instead of `/admin/llm/models/managed`.

HTTP API Connector credentials use `connector:<id>` scope and empty Provider
fields. Create them separately before testing authenticated tools. Provision
the outbound HTTP policy needed for the target API. Bundle apply is sequential
and can partially succeed; inspect the results before retrying.

Go integrations must update `pkg/adminclient` to `pkg/admin/client` (package
`client`), `pkg/gatewaybundle` to `pkg/gateway/bundle`, `pkg/agent/runtime` to
`pkg/agent/execution`, and runtime adapter imports to `pkg/agent/runtimebackend`.
Helpers moved into `internal/` are unavailable to external modules; use the
designated public distribution entry points. Strict JSON boundaries now reject
duplicate keys, malformed Unicode and trailing JSON; correct producers instead
of relying on permissive decoding.

## Upgrading to v0.7.3

v0.7.3 requires explicit repair of configurations that use any of these shapes:

- Provider-only LLM targets (`direct-provider`, `provider_target` or outer
  `target_policy.provider_id`). Configure Providers and expose
  their route-visible names; conversion requires a chosen model allowlist.
- Agent `policy.budget` objects, including empty or all-zero objects. Budgets
  are not enforced; the field must be absent or null.
- Equal-score intersecting route matches across LLM, MCP and Agent routes,
  including disabled routes and static/dynamic ties. Static routes no longer
  take precedence. Native A2A matching covers every HTTP method.

These checks apply to persisted and static configuration. An invalid stored
record can prevent startup; Admin cannot repair a server that cannot start.
The historical `cliauth_credentials` table is unchanged.

1. Retain the existing binaries or image digest. Back up the SQLite store
   consistently and preserve the original static files before changing either.
2. From the v0.7.3 source checkout, run
   `scripts/repair-architecture-config --db /absolute/path/gateway.db`, adding
   `--static-config` for the complete static configuration. Inspection opens the
   database read-only and does not start the gateway. For Caddy, adapt the
   Caddyfile without provisioning and inspect the JSON with `--caddy-json`.
3. Follow the [offline recovery guide](architecture-config-recovery.md) to
   prepare explicit conversions, budget removals and route replacements or
   deletions. Stop all services using the files before applying repairs and
   supply `--service-stopped` and an unused `--backup` path with the `v0.7.3`
   checkout. Conflicting Provider targets
   require an explicit choice. Database and static-file repairs are separate
   operations, so validate the complete prospective configuration together.
4. Repeat inspection until it reports an empty array with exit code zero.
   Update Bundle sources and other configuration templates to the same shapes,
   then start v0.7.3 and verify the manifest version, health and expected routes.
5. If rollback is needed, stop v0.7.3 and restore the retained binaries or image
   together with the matching pre-upgrade database and static files. Restore
   SQLite as a standalone file without stale `-wal`/`-shm` companions; do not
   assume a binary-only rollback reverses configuration repairs.

Agent and Provider mutations whose persistence outcome cannot be confirmed now
block new execution and conflicting writes for that resource. Inspect
`GET /admin/agents/{id}/mutation` or
`GET /admin/llm/providers/{id}/mutation`; their matching `POST .../{id}/recover`
endpoints verify stored facts without replaying the write. See
[mutation recovery](configuration-mutation-recovery.md).

Provider deletion now rejects remaining Provider credentials as well as LLM
route references. Remove or reassign those dependencies explicitly before
retrying deletion; credentials are never cascade-deleted.

HTTP/ACP common-turn session ownership is scoped by route, VirtualKey, Agent
and runtime configuration; sharing a VirtualKey shares that client identity.
Clients must retain their own returned IDs. ACP ownership is process-local and
bounded; restart or eviction can require a new session. LLM ingress still
defaults to a 16 MiB JSON body limit; larger
requests require explicit Caddy `max_llm_request_body_bytes` or standalone
`--max-llm-request-body-bytes` configuration.

## Upgrading to v0.7.2

v0.7.2 adds no protocol or persisted-resource migration. It corrects metrics
aggregation and filtering, adds the unified interaction timeseries endpoint,
and updates Eino from v0.9.15 to v0.9.22.

Builtin Agent definitions that set
`runtime.builtin.middlewares.agentsmd.max_total_bytes` now receive a strict
cumulative content cap: a document that crosses the remaining budget is
truncated and later documents are omitted. Definitions that leave the value at
zero remain unlimited.

## Upgrading to v0.7.1

v0.7.1 changes distribution and onboarding, not gateway protocols or persisted
resource schemas. Verify the new archive with `SHA256SUMS`, run `manifest` on
all three binaries, and keep the runtime (`agw`, `agwd`) and validation
(`agwctl`) manifest projections distinct. Follow the
[release installation guide](install-release.md) for mounts, Admin auth, and
rollback preparation.

## Upgrading to v0.7.0

### Admin request boundaries

All Admin routes validate the complete received body before dispatch. A body
over 4 MiB returns bounded JSON `413`; compressed request bodies return `415`.
For Bundle apply, that HTTP boundary applies to each resource sent to the
server, not to the total local YAML file. Generic panic recovery returns bounded
JSON `500` without exposing arbitrary panic diagnostics.

### Extension configuration and consumer APIs

Internal extension configuration moved out of Caddyfile, Caddy JSON, and
standalone static Bundles. Put extension envelopes in a Bundle and apply them
through an authenticated Admin mount. Startup and reload do not import them
into ConfigStore.

The Caddyfile extension directive, Caddy app JSON `extensions` field, and static
bootstrap behavior were removed. External extension consumers must also account
for removal of `BootstrapOptions.StaticExtensions`, `Envelope.Source`, and
`GatewayBundle.ValidateForStaticConfigWithRegistry`; `extension.NewManager`
accepts only its current context, registry, and persistence dependencies.

### Secret references

Secret-bearing extension fields use declared reference objects in this exact
form:

```json
{"$secret_ref":"env:NAME"}
```

Literal secrets and undeclared reference objects fail validation. Local
validation checks syntax without reading the environment. Server preparation
resolves the value separately, while persistence and Bundle export retain the
reference token rather than the resolved secret.

### Limiter selection and generations

Limiter selection schema 1 chooses a linked, configured backend with
`backend_module_id` and `backend_type`. `timeout_ms` accepts 1–1000 and defaults
to 100; `failure_mode` defaults to `closed`. Exhaustion returns `429` with
`Retry-After`; backend failure or timeout returns a bounded `503`. Explicit
`open` mode admits degraded traffic, but cancellation, shutdown, and retired
policy errors never fail open. A consume is not retried because its outcome may
be ambiguous.

Policy or backend identity changes reset and fence the affected generation.
Unchanged dimensions preserve quota state, as do unrelated prepared-handle and
connection refreshes. Request admission always uses the current prepared
handle.

## Stores from before the v0.5.0 CLI-auth cutover

This older migration applies only when a store has not
completed the external CLI-auth cutover documented since v0.5.0. The historical
table name remains `cliauth_credentials`, but current credential and route
values use `oauth_token`.

Stop the gateway, take a consistent database backup, and inspect the affected
rows before applying:

```sql
UPDATE cliauth_credentials
SET data = json_set(data, '$.type', 'oauth_token')
WHERE json_extract(data, '$.type') = 'cliauth_token';

UPDATE routes
SET config = replace(config, '"cliauth_token"', '"oauth_token"')
WHERE config LIKE '%"cliauth_token"%';
```

Install the external refresh executable and configure
`credential_refresh_command` in Caddy mode, or
`--credential-refresh-command` plus repeatable
`--credential-refresh-arg` flags in standalone mode. Refresh is request-driven;
the first request after an idle period can wait up to 30 seconds. A failed
refresh rejects that credential for the current attempt.
