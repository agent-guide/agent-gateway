# Connector domain

`pkg/connector` owns persisted `connectors`, immutable HTTP tool catalogs,
connector management and shared admission. `execution/` defines common generation
leases and tool execution contracts. Parallel `mcp/` and `httpapi/` packages own
upstream execution; `mcp/` also owns MCP configuration, discovery and session
resources. Neither executor nor `execution/` imports this root package, Agents or
Admin/persistence. Tool catalogs and call outcomes use SDK MCP types across
both executors, the builtin bridge and HTTP adapters. Return defensive copies
of mutable SDK-cached results. HTTP execution must not enter MCP
reconnect/retry paths.
MCP exclusive retirement callbacks check competing work and detach sessions
under Manager snapshotMu; close detached resources outside that lock. Display
edits retain the immutable MCP Target and its connection semaphore. `einotool/` is the shared builtin adapter and emits no usage.

Connector `id` is the required, case-sensitive, immutable reference identity;
`name` is mutable, non-unique display text. Do not introduce a `slug` alias or
resolve objects by display name. Update bodies may omit ID or repeat the target
ID; reject a different ID before guards, persistence or publication. Display
renames preserve all references, credential scopes and approval-entry strings.
Tool names have the protocol's separate callable-identity semantics.

Root `type` selects exactly `mcp` plus `mcp`, or `http_api` plus `http_api`.
Removed flat connection fields and management names are errors, including null
aliases. The offline conversion path is `scripts/repair-architecture-config
--convert-connectors`; startup never migrates the old physical table.

Preserve MCP transports, inline auth/env and inert auto_auth. HTTP auth resolves
one explicit credential on every call with exact `connector:<id>` ownership.
Configuration validity does not require credential readiness. Secrets never
enter catalogs, prepared clients, HTTP summaries or model-visible errors.

HTTP tools share argument validation, mapping and results through immutable
handles. Snapshots/catalogs are defensive, GC-managed memory; request paths never
read ConfigStore. Do not add snapshot reference counting or multi-generation
session drain merely to permit edits.

The simplified design requires display-only name/description edits to preserve
MCP sessions and execution/catalog generations. Reject every mcp/http_api/audit
edit and deletion while referenced by an Agent/MCPRoute or busy with admitted/
queued work, remote discovery or initialization, including direct Admin calls.
Idle cached sessions and uninvoked handles do not themselves count as busy.
Check references/busy and invocation admission atomically without holding locks
across network I/O. Stale execution-generation handles fail closed after an
allowed edit. Explicit disablement/credential revocation remain admission
controls. CloseContext stops admission, cancels work, closes owned sessions/processes and
waits within the host budget; retain close/deadline errors and fence late publication.

Readiness queries and execution consult current credential memory; no additional
readiness notification/cache/reverse-index subsystem is required. Executors and
managers own their network/process resources. Cache/checkpoint owners remove
unused graphs and permissions; Go GC reclaims unreachable configuration objects.

MCP upstream sessions remain connector-scoped, without caller isolation. Preserve
Agent MCP-route uniqueness and historical event ServiceID/SQLite service_id.
Logical observation belongs to builtin/MCP ingress; HTTP child spans are tracing
only. Do not change Prometheus labels or protected public event DTOs implicitly.

The complete target is docs/design/connectors.md. Objects update independently;
Bundle apply is sequential with partial success. Do not add cross-resource
transactions, composite publication, group endpoints or group recovery. Release
references before deletion; retain per-resource pending-write protection.

Builtin tool bridges and custom factory dependencies use `connector/execution.Resolver`
and retained `Lease` exclusively. Observation wraps the Lease and preserves its
descriptor, catalog, generation rejection and full CallOutcome; no ToolCaller fallback.

Internal MCP tool catalogs and unpaged Admin discovery collect all pages, bounded
to 100 pages and 10,000 tools. Repeated cursors, cancellation, page failures or
limit exhaustion reject the whole catalog; never cache a partial catalog. External
MCP ListToolsPage preserves one-page cursor/nextCursor semantics.

The official Go SDK owns upstream MCP framing, negotiation and request
correlation. All transports share one initialization/publication path. The SDK
closes failed connections. Startup owns a connected candidate until cache
handoff, and Engine owns the candidate after handoff, including rejected
publication. Preserve close errors and detach caller cancellation after success.
Retain the configured or derived legacy SSE POST URL and enforce egress on
all HTTP requests. Keep a single exclusive reconnect for read-only operations.
Known request rejections, including missing resources, keep the session ready.
Replay a tool call only when its own HTTP response confirms a missing upstream
session. The SDK can report the same terminal session error to other calls.
Return a defensive copy of the upstream handshake for Connector inspection.
The dispatcher projects only gateway-supported capabilities for MCP ingress.

HTTP CallTool owns summary capture, safe error mapping and uncertain-write
CallOutcome construction. Root leases only validate identity/catalog, admit and
dispatch; keep raw HTTP execution/capture private to httpapi.

Use Connector terminology for domain helpers, identifiers and errors. Manager
fields distinguish httpEngine/mcpEngine and MCP targets; the MCP engine separates
upstreamSessions resources from sessionViews inspection data. Historical event
ServiceID and SQLite service_id are intentionally retained.

Host-owned `connector_egress` defaults to `unrestricted` for trusted administrator
configuration. Optional `public_only` permits public HTTPS 443 plus exact
`allow_origins` exceptions (including private destinations), shared by HTTP API
and MCP HTTP/SSE. `egress/` owns policy, all-answer DNS checks and the guarded MCP
client; pin admitted IPs and verify peers, including redirects and SSE POSTs.
MCP stdio is outside network policy. Policy is fixed during host assembly and
changes through reload/restart. No HTTP-only policy files, CIDR rules or legacy
flags remain. HTTP admission retains fixed active/queued defaults (128/256 global,
16/32 per connector); it is separate from the egress policy.
