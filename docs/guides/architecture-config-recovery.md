# Inspect and repair gateway configuration offline

Use the repository tool `scripts/repair-architecture-config` with the Go
toolchain to inspect an existing SQLite configuration database and the static
configuration that will be loaded with it. It does not start the gateway, call
Admin, perform Agent Card requests, or run schema migrations. Inspection opens
SQLite read-only and reports resource IDs, fields, and repair actions as JSON.
An existing legacy `mcp_services` table requires conversion even when empty.
An empty array and exit code zero indicate a successful recheck. Relative file
paths are resolved from the directory where you invoke the script.

```sh
scripts/repair-architecture-config --db /absolute/path/gateway.db \
  --static-config /absolute/path/gateway.static.yaml
```

Omit `--static-config` if there is no static configuration. Omit `--db` when
inspecting a standalone static file. Supply the complete configuration: repairs
check resource references against the union of both sources, including empty
families. Route and Agent IDs must be explicit. Use concrete values for fields
containing environment substitutions when preparing inspection inputs.
Static input is also checked against startup restrictions. Standalone startup
Bundles accept only `providers`, `providerModels`, `logicalModels` and
`llmRoutes`. LLM routes must expose explicit upstream bindings or LogicalModel references.

Agent `resources` declarations may retain deleted Provider or VirtualKey IDs.
HTTP Agent `auth_ref` may retain a revoked credential. Runtime readiness and
execution enforce credential eligibility. Connector references, Agent route
dependencies, and ingress targets must still exist and have the expected kind.
For unknown or repeated Agent fields, supply a complete corrected definition
in an Agent `replace` operation. Check the top-level names as well as
`runtime`, `policy`, `routes` and `resources`. Remove response-only fields
such as `source` and `runtime_status` from saved Admin responses.
For a builtin configuration reported under `runtime.builtin`, use an Agent
`replace` operation with the complete corrected record. Move workflow tools
to the children that use them. Disable root middleware for sequential,
parallel, loop and planexecute. Remove inherited retry from planexecute
or supply a model without retry on that node. Include `llm_route_id` in each
nonempty child or role model override, or omit the model to inherit it.
If a timeout exceeds 9223372036 seconds, check the units and replace it
with the intended whole seconds. Zero selects the default.
Correct unknown or duplicate fields in `runtime.builtin` in the replacement
record. Use `permissions.mode: interactive` for manual approval. Omitting
the mode enables automatic approval. Replace blank Connector tool names
with the intended explicit names.
Omitting the tool list or supplying an empty list selects the entire catalog.
Keep the topology within four levels including the root and children with
no explicit topology. Run validation again before applying the repair batch.

For Caddy, adapt the Caddyfile without provisioning the server, then inspect
the resulting JSON:

```sh
./agw adapt --config /absolute/path/Caddyfile --adapter caddyfile \
  > /absolute/path/caddy.json
scripts/repair-architecture-config --db /absolute/path/gateway.db \
  --static-config /absolute/path/caddy.json --caddy-json
```

For a Caddyfile source, edit the reported route declarations explicitly and
repeat adaptation and inspection. The tool can repair the adapted JSON if
that JSON is the configuration you actually run. It does not rewrite the
Caddyfile from adapted JSON.

## Repair invalid ACP pool settings

For host settings, fix invalid or repeated options in the source
`agent_gateway.acp` block, then repeat adaptation and inspection. Adapted
Caddy JSON accepts duration strings or integer nanoseconds. Keep each
top-level Bundle field only once, including fields with a null value.

For negative `runtime.acp.idle_ttl` or `max_instances` values or repeated fields,
use an explicit Agent `replace` operation with the complete corrected definition.
Keep one spelling of each Agent, runtime and ACP field. Case variants count
as duplicates. Keys inside `env` and `config_overrides` remain case-sensitive.
Omit a pool setting to inherit the gateway default, or use
`idle_ttl: 0` to keep live idle processes. Recheck the repaired store and
update any source Bundle before restarting the gateway.

## Repair ACP launcher references

The exporter can convert stored legacy Codex and OpenCode Agents that use the
built-in executable. It sets `runtime.acp.launcher` and carries legacy Codex
adapter arguments into `runtime.acp.args`. For legacy Codex Agents, it removes
the previously unused `default_model` field so Codex continues to select its
model from its own configuration. To enable gateway model selection, supply an
explicit Agent replacement with a model supported by the adapter's advertised
ACP option. Update the Agent definitions in any source Bundles you still use
for online apply.

For a legacy Agent that specifies a different executable or options that require
a deployment decision, include an explicit Agent `replace` operation in the
repair batch. Choose an existing launcher or include an `acp_launchers`
`create` operation with the executable, its fixed startup arguments and optional
`cwd_flag`. Use a custom ID for an adapter you need to preserve.

The names `codex` and `opencode` are reserved. If a database has a row under
either name, explicitly delete it and replace or delete each affected stored
Agent in the same batch. Update any affected Agent definitions in your source
Bundles as well. For routine adapter
registration on a running gateway, use `acpLaunchers` in a
[GatewayBundle](bundle-yaml.md).

To archive historical ACP service IDs and backfill confirmed Agent IDs in
usage records, run the separate `--prepare-acp-usage` operation. Follow the
[SQLite usage upgrade steps](upgrade.md#upgrading-the-sqlite-usage-schema).

## Generate a repair batch from SQLite

Run the exporter against the old database. It opens SQLite read-only, validates
the prospective configuration in memory, and writes the operations to a new
file with owner-only permissions.

```sh
./scripts/repair-architecture-config --db /absolute/path/gateway.db \
  --export-repairs ./repairs.json
```

The exporter extracts stored inline logical models, removes unsupported Agent
budgets, and converts legacy ACP Agents that use built-in adapters. Review the
generated operations before applying them with `--repair`.

Include the deployment's `--static-config` on export, apply, and recheck when
applicable. For an old `mcp_services` table, include `--convert-connectors` on
export and apply. A successful export always creates the specified file. When
there are no record changes, the file contains `[]`. Applying an empty batch
performs the read-only recheck. If connector table conversion is the only
required change, apply the batch with `--convert-connectors` and `--backup`.

Some repairs need a deployment decision. For a legacy Provider-only route,
specify the allowed upstream models explicitly. Repeat `--allow-model` to expose
more than one model or to select models for other routes.

```sh
./scripts/repair-architecture-config --db /absolute/path/gateway.db \
  --export-repairs ./repairs.json --allow-model chat-prod=gpt-4.1
```

Escape `=` in a route ID as `\=` and quote the argument in the shell, as in
`--allow-model 'chat\=prod=gpt-4.1'`. Keep `=` in upstream model names literal.

For other explicit choices, such as which competing route to keep, save the
chosen operations in `choices.json` using the format below. Rerun export with
`--repair ./choices.json` to include them in the validated batch. The tool
reports remaining issues and only writes a file after the full recheck passes.
Choose an unused output filename.

## Repair VirtualKey route grants

A SQLite route `delete` operation removes the route ID from each affected
VirtualKey in the same transaction. For historical references to routes that
are already gone, add one operation per affected VirtualKey to the batch.
Use management IDs only. For example, this batch handles two keys.

```json
[
  {"family":"virtual_keys","id":"team-a","action":"prune-missing-routes"},
  {"family":"virtual_keys","id":"team-b","action":"prune-missing-routes"}
]
```

Include the complete static configuration. The tool retains references to
existing routes, including disabled ones. It preserves unrestricted keys and
disables a key that loses its last grant with `route_grant_required: true`.
An explicit new grant is required before reactivation. Validate the whole
batch with the read-only exporter above. Stop the services and use the
backup and repair steps below before applying changes.

## Prepare explicit repair operations

Stop every service using the database or static file before repairing it.

Write a JSON array of operations. This example converts one direct target,
deletes an ambiguous route selected by the operator, and explicitly removes an
unenforced Agent budget:

```json
[
  {"family":"routes","id":"chat","action":"convert-target","data":{"models":[{"name":"gpt-4.1","upstream_model":"gpt-4.1","capability_overrides":{"streaming":true,"tools":true}}]}},
  {"family":"routes","id":"duplicate-chat","action":"delete"},
  {"family":"agents","id":"assistant","action":"remove-budget"}
]
```

Supported families are `routes`, `agents`, and database-backed `connectors`,
`virtual_keys` (only `prune-missing-routes`), `provider_models`, `logical_models`, and `acp_launchers`. ACP launcher operations
use `create` for new definitions, `replace` for existing definitions, and
`delete` when removing a definition. Resolve its Agent references in the same
repair batch.
Use the legacy `mcp_services` family with `--convert-connectors` when repairing
rows during the stopped-service conversion described below. `replace` supplies
a complete raw record in `data`, with the same ID. Route replacement uses the persisted
envelope (`kind`, `protocol`, `match_policy`, `auth_policy`, and `target_policy`),
including `target_policy.connector_id` or `target_policy.agent_id` for those
route kinds. Use `at` or `a2a` for AgentRoute replacements. Omitted record
fields are not merged with old values.

`convert-target` classifies the legacy Provider ID before normalization, rejecting
conflicting outer/inner IDs. Its `data.models` must explicitly enumerate allowed
route names and upstream model names. It never infers access from a Provider's
default or catalog discovery. Optional `data.default_model` names an exposed
entry; a single entry becomes the default automatically.

The converter replaces the route with explicit bindings in the SQLite repair
transaction or the chosen static file. Existing model policies still apply. If an
entry supplies `capability_overrides`, the converter creates a missing policy for
that binding in the same repair. If the existing policy has different overrides,
use a `provider_models` `replace` operation before converting the route.
Discovery supplies capabilities for direct bindings.

Empty values, non-string IDs, and invalid target shapes fail conversion.
Conversions never pick a winner between conflicting providers or routes.
Budgets, including an empty object, require explicit removal or replacement.
One failing operation or any remaining reported hazard prevents the entire
batch from being committed. Deleting an Agent or route still referenced by
other resources also fails the full recheck.

## Apply and verify

Choose an unused backup filename; the tool never overwrites a backup.

```sh
scripts/repair-architecture-config --db /absolute/path/gateway.db \
  --repair /absolute/path/repairs.json --target db \
  --backup /absolute/path/gateway.before-repair.db
scripts/repair-architecture-config --db /absolute/path/gateway.db
```

Supply `--static-config` on both commands when the service also loads static
configuration. SQLite backup uses `VACUUM INTO`, including committed WAL
contents, with private file permissions. The repair transaction stages the
whole batch, validates references, writes, reads back, and rechecks before
commit. Failure rolls back the batch; its pre-mutation backup remains available.
Readback compares the complete stored configuration with the staged result,
including ProviderModels (identified by provider and upstream model) and extension
envelopes, so silently ignored writes and cross-table trigger changes roll back.
Extension checks validate stored envelopes without starting module factories or
resolving secrets.

To repair the static file separately, use `--target static` with
`--static-config`, `--repair`, and `--backup`. Supply `--db` when you need
read-only reference context. Static repair saves a private
backup and atomically replaces that file after rechecking the emitted bytes.
Database and static repairs are separate operations, not a shared transaction.
When both sources need repair, prepare and inspect repaired static input first
without changing the running service's input, then perform the stopped-service
repair with the complete prospective configuration.

After a clean inspection, restart the service with the repaired files and
verify its normal health and route behavior. To restore, stop the service,
restore the pre-repair database as a standalone SQLite file (do not retain
stale `-wal`/`-shm` companions), or restore the static backup, and inspect again
before restarting. Backups can contain credentials; retain them privately.

## Convert the legacy MCP service layout

Stop all processes using the SQLite file. Keep the backup private: legacy MCP
inline authentication and environment values may contain secrets. Run:

```sh
scripts/repair-architecture-config --db /path/gateway.db --convert-connectors \
  --backup /path/gateway.before-connectors.db
```

Include `--static-config` when the gateway loads static configuration. If the
static input also needs edits, prepare the updated source before running the
conversion and pass that file as context. Export and apply use it to validate
references and route conflicts across both sources. Conversion writes only the
SQLite database.

The conversion validates the prospective configuration, atomically renames the
physical table to `connectors`, nests MCP connection fields, and rewrites stored
Agent and MCP-route references and target discriminators. It preserves IDs,
metadata and inline auth/env/auto_auth without creating credentials. Failure
rolls back the complete conversion. A pre-existing target table is a conflict;
inspect and explicitly repair it before converting. Startup/Refresh never
perform this conversion or read old formats as aliases.

For damaged legacy rows, add `--repair /path/operations.json` to the same
conversion command. Explicit `replace`/`delete` operations address the old
`mcp_services` family; repairs, reference conversion, validation and table cutover
then share one transaction and backup. No partially repaired layout is published.

## Extract legacy inline logical models

The current model catalog uses `provider_models` for the concrete records already
stored in SQLite `model_configs`, plus a separate `logical_models` table. Current
Bundles use `providerModels` and `logicalModels`. Rename the former
`managedModels` Bundle field explicitly when editing your deployment files.

The exporter selects persisted routes with inline `model_targets[].candidates`.
Use the following operation to select one manually.

```json
[
  {"family":"routes","id":"chat-prod","action":"extract-models"}
]
```

Run the normal stopped-service repair command with this operation file, an unused
backup path, and all applicable static configuration. Extraction creates a stable
route-scoped LogicalModel ID for each old target, preserves route-visible names,
upstream model bindings, effective strategy and fallback, and replaces the route
policy with `type: models` references. The operation inserts independent models
and updates routes in one SQLite transaction, checks the complete graph, and
reads it back before commit. Each binding needs an existing Provider. Add a
ProviderModel with an explicit `create` operation when the binding needs a
model policy. Unknown inline target or fallback fields and conflicting generated
IDs require an explicit route replacement. Inspection
reports old inline fields without requiring normal startup decoding. After
extraction, restart and use Admin or Bundle to manage shared definitions.

Use family `provider_models` with a compound storage ID encoded as a JSON tuple
string. Use `create` for a missing model and `replace` for a damaged model.
Both operations require matching `provider_id` and `upstream_model` and an
explicit `enabled` boolean in `data`.

```json
{"family":"provider_models","id":"[\"p\",\"m\"]","action":"create","data":{"provider_id":"p","upstream_model":"m","enabled":true}}
```

Inspection reports stored records with omitted or null `enabled`. Replace them
with `enabled: true` to retain an enabled legacy binding, or set it to `false`
to disable the binding.
LogicalModel replacement uses family `logical_models` and its ordinary `id`.
Both replacements participate in the normal backup, graph validation and readback
transaction; delete is available after releasing all references.

## Model route constraints

ProviderModel routes use one Provider and real upstream model names. Mixed target
kinds, concrete aliases and multiple direct Providers are rejected at startup and
on refresh/writes. `inspect` reports these policies without starting the host.
Use a `routes` `replace` operation to keep only one kind and one direct Provider;
set each concrete target name and `default_model` to the chosen upstream name.
If cross-provider selection or an alias is required, create a LogicalModel with
explicit candidates and replace the route with logical references. Alternatively
split routes across distinct paths. `convert-target` also requires each selected
model's `name` to equal `upstream_model`.
