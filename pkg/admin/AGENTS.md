# Admin transport adapters

`client/` contains the Admin HTTP client (`package client`). Callers may import
it as `adminclient`. It shares server DTOs through explicit imports of `pkg/admin`;
keep server handlers independent of the client package.

Root rules and the affected subsystem AGENTS apply. Provider, VirtualKey,
credential, route, Agent and extension business invariants belong to their
application managers; every internal, HTTP and Bundle entry must share them.
Do not restore reference checking or multi-store mutations in HTTP handlers.
Use the gateway's shared route and VirtualKey managers for all writes.
VirtualKey POST and PUT require JSON objects and reject unknown or
repeated fields, including case variants, before the manager sees a replacement policy.
A missing grant target or an attempt to enable a key that still requires
a route grant returns HTTP 400. Map a missing VirtualKey to HTTP 404
from the manager result, including concurrent deletion during a write.
Reject null, unknown or repeated fields in Admin permission decisions before
invoking a resolver. A malformed request must leave the approval pending.
Use agent.DecodeDefinition for Agent writes to reject unknown and repeated
fields, including the enclosing runtime policy. Keep response metadata out of writes.
Use decodeAdminObject for Agent resource replacements. Reject null bodies,
unknown fields and duplicate fields, including case variants of routes and resources.
Leave Agent run and approval retirement to definition listeners. An Admin
handler must never sweep an Agent ID after a write has published a new definition.
AgentRoute requests and responses use `at` for Agent Turn Protocol and `a2a`
for native A2A. An omitted or empty request protocol defaults to `at`.

Routes() is only the endpoint registry. providers.go and virtualkeys.go own their
DTOs and HTTP adapters; metrics.go owns typed protocol query flows and
metrics_query.go owns common bounded parameters. Keep each endpoint's explicit
filter allowlist, typed result and error status. Common query/response helpers
must not turn different protocol contracts into untyped maps or arbitrary SQL
filters. The metrics summary's query error remains 500; detail query errors remain
400. The `/admin/memory` namespace is reserved for future endpoints.
Share the ACP runtime response types with the Admin client. Keep `agent_id`
on pooled instances, in-flight turns and pending permissions. Expose the
scoped `thread_id` for operator recovery on instances and in-flight turns.
ACP metrics use `launcher_id` for the launcher filter, grouping dimension,
and event response field. Both global and per-Agent interaction listings
accept `permission_request_id` as a filter.

Preserve the shared full-body limit, compression rejection, authentication mount,
CORS, logging and JSON recovery boundaries. Pending mutation errors are projected
through controlplane.go with safe identities and bounded Retry-After metadata.

Expose gateway-wide ACP pool gauges, capacity rejections and initialize
failure counters on the Prometheus endpoint without per-Agent or thread labels.

Model APIs use `/admin/llm/models/provider` for concrete compound identities and
`/admin/llm/models/logical` for independent logical IDs. Route model targets are
direct upstream bindings or logical references. Concrete targets and logical
candidates can use discovery without a managed ProviderModel. Keep graph validation and deletion protection in composed managers,
including disabled references. ProviderModel and LogicalModel PUT identities must
match the path; no managed-model endpoint aliases remain.

`GET /admin/acp/launchers` lists all registered launchers in ID order with
`is_custom`. Bundle export uses the custom entries.
`POST /admin/acp/launchers` sets one custom definition by ID for Bundle apply.
Gateway owns validation, the store transaction, and runtime publication.
