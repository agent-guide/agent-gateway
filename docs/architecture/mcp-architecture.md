# MCP Architecture

## Scope

This page describes the implemented MCP gateway architecture. The gateway
serves client-facing MCP JSON-RPC over HTTP POST and applies route and
VirtualKey policy. A publishing route can expose an upstream MCP server or the
configured tools of an HTTP API connector.

Tool policy decisions that are not yet shipped are defined separately in
[MCP Tool Policy](../design/mcp-tool-policy.md).

## Components

```text
MCP client
  -> http.handlers.agent_route_dispatcher (mcp enabled)
  -> pkg/dispatcher.Handler.dispatchMCP
  -> pkg/gateway/mcproute resolver
  -> pkg/dispatcher/internal/mcp (JSON-RPC ingress and runtime tracking)
  -> pkg/connector.Manager (admission and execution-generation checks)
     -> MCP connector -> pkg/connector/mcp.Engine (connector-scoped sessions)
                      -> modelcontextprotocol/go-sdk -> MCP server or process
     -> HTTP API connector -> local tool catalog for initialize and tools/list
                           -> pkg/connector/httpapi.Engine for tools/call
```

The shared `pkg/gateway/routecore` manager persists and matches LLM, MCP, and
Agent routes. `pkg/gateway/mcproute` projects an MCP route from that common
record and resolves its target `connector_id`. `pkg/connector` owns configuration and shared
admission; `pkg/connector/mcp` owns protocol execution and gateway-visible
sessions. The official Go SDK owns upstream negotiation, framing, request
correlation and transport-specific handles. The Connector engines, dispatcher,
Admin Go client and builtin tool bridge share SDK types. MCP results use SDK
JSON fields, including an omitted `isError` on successful tool calls.

## Configuration And Storage

MCP and HTTP API connectors are stored in `connectors`. MCP routes share the
`routes` store with other route families and use:

- `kind: mcp`;
- `protocol: mcp`;
- host, path-prefix, and method match policy;
- optional VirtualKey admission;
- a target policy containing the `connector_id`.

MCP connector definitions select one upstream transport:

- Streamable HTTP with a URL and optional upstream authentication;
- stdio with a command, arguments, and controlled process environment;
- legacy HTTP+SSE with stream and POST endpoints.

Connectors and routes participate in Admin CRUD, GatewayBundle validation,
export, and idempotent apply. Runtime sessions and request history are not
configuration objects.

HTTP API connectors define a tool catalog with input schemas and HTTP request
mappings. See the [HTTP API connector guide](../guides/http-api-connectors.md).

## Request Flow

```text
HTTP JSON-RPC request
  -> route match
  -> VirtualKey validation and rate-limit admission
  -> MCP envelope and method validation
  -> connector resolution
  -> MCP connector: use its upstream session for connector operations
  -> HTTP API connector: serve tool discovery locally and map tool calls to HTTP
  -> write the MCP JSON-RPC response
  -> finish the interaction event
```

The MCP ingress handler uses bounded, strict JSON parsing to validate request
envelopes and retain exact JSON numbers for IDs and arguments. The upstream
transport uses the MCP SDK codec.
It handles tools, resources, resource templates, prompts, completions, ping,
roots and the supported notifications. External discovery preserves one page
and its `nextCursor`. Internal tool catalogs collect all pages, up to 100 pages
and 10,000 tools, and reject incomplete catalogs.

Ingress serves the handshake-based HTTP POST/JSON profile through
`2025-11-25`. It negotiates independently of the upstream, so a gateway client
can use the legacy handshake with a `2026-07-28` upstream. The gateway reports
its own server identity and intersects MCP upstream capabilities with the
methods it exposes. HTTP API connectors advertise the tools capability from
their local catalog. Upstream-only subscriptions and change notifications are
omitted.

The Admin Connector capabilities endpoint reports the upstream handshake
identity, negotiated version, and capabilities. HTTP API connectors report
their local tools capability.

## Transport Runtime

### Streamable HTTP

The SDK client probes modern `server/discover` and falls back to legacy
`initialize`. It sends per-request protocol metadata to modern upstreams.
For legacy sessions it retains `Mcp-Session-Id` and terminates the session
when closing. Either mode can receive a JSON or SSE response to a POST.
The connector injects configured authentication and applies the host's egress
policy to upstream HTTP requests.

### stdio

The SDK command transport starts the configured command with its arguments
and environment, exchanges newline-delimited JSON-RPC over the pipes and
terminates the process on session close. The modern discovery probe has a
one-second budget so older commands that ignore it can still initialize.
Cancellation interrupts a blocked write to stdin and closes that connection
because an incomplete JSON-RPC frame can remain in the pipe.

### Legacy SSE

The SDK SSE client reads the event stream and sends requests to the
connector's selected POST address. The gateway supplies the configured
`post_url` or derives the existing `/message` endpoint from the stream URL.
The same egress client checks GET, POST and redirect destinations.

## Sessions

`pkg/connector/mcp` owns upstream session resources, while Manager coordinates
admission, mutation exclusion and bounded shutdown. Transport clients own
upstream handles such as `Mcp-Session-Id`, but raw upstream ids are not the
gateway's sole session identity. This separation lets the connector engine close
or replace transports without changing route identity.

Initialized connections exist for Streamable HTTP, stdio and legacy SSE.
A failed read-only call on a reused connection can reconnect once when it
holds exclusive admission. Invalid parameters, missing methods and missing
resources keep the session ready. Tool calls are replayed only after a confirmed
missing upstream session. The Admin API exposes connector session inspection
through `GET /admin/connectors/{id}/sessions`.

## Runtime Tracking

The shared `pkg/gateway/mcproute/tracking` ingress registry tracks:

- in-flight requests;
- cancellation state;
- the latest progress for up to 1,000 route/token pairs, including upstream
  notifications associated with their ingress requests;
- bounded completed-request history.

Read-only snapshots are available from:

```text
GET /admin/mcp/runtime
GET /admin/mcp/runtime/inflight
GET /admin/mcp/runtime/progress
GET /admin/mcp/runtime/history
```

Inbound `notifications/cancelled` update request cancellation. Upstream
progress is captured in runtime state; it is not relayed as a complete
downstream progress stream.

## Security Boundary

The dispatcher terminates caller authentication. A VirtualKey is validated
against the matched route before the service executes. Upstream credentials
belong to the connector transport and are not copied from caller
`Authorization` or `x-api-key` headers.

Transport implementations do not own route authorization or tool policy.
This keeps security decisions at the protocol-aware dispatcher and service
layers rather than embedding them in HTTP or process plumbing.

## Observability

Each accepted MCP request uses the shared interaction span and produces an
`MCPUsageEvent`. Events record bounded route, service, method, tool, success,
latency, cancellation, Agent correlation, and optional audited argument
dimensions. SQLite persists them in `mcp_usage_events`; the same events feed
unified interaction queries, Prometheus counters, and optional OTLP export.

## Current Limits

- Runtime tracking observes progress. The gateway replies with JSON and does
  not expose a downstream progress stream.
- Modern discovery and per-request metadata are supported on upstream Streamable
  HTTP and stdio. Ingress offers the existing handshake-based HTTP profile.
  Results requiring further client input are rejected as unsupported.
- The SDK validates upstream wire types. For example, tool content must be
  an array of MCP content blocks.
- Completed request history is bounded and in memory rather than durable.
- Runtime Admin endpoints are inspection-oriented; they do not provide a
  general mutation API for arbitrary session state.
- Route-level tool filtering, aliasing, rewriting, and synthetic tools are not
  part of the current runtime.

## Session sharing boundary

The service manager currently caches discovery and execution transport sessions
by service ID; caller/Agent/VirtualKey isolation is not a property of that cache.
MCP route declarations remain exclusive for attribution. This rule does not prove
isolation between different routes pointing to the same service. Removing it is
handed off until a neutral trusted execution scope partitions stateful sessions;
see the [Proposed sharing contract](../design/mcp-route-sharing.md). Current
attribution fallbacks and historical queries remain unchanged.
