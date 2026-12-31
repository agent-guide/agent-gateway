# Architecture Overview

## 1. Scope

This document describes the current architecture of `agent-gateway` as it
exists in the repository today. Proposed capabilities are documented
separately under `docs/design/`.

## 2. Design Goals

The project is built around four practical goals:

- Reuse Caddy's module system and config model where they fit, while keeping the core runtime reusable by the standalone daemon
- Expose familiar LLM-compatible HTTP APIs to agent clients
- Centralize provider configuration, upstream credentials, and gateway-side API keys
- Keep LLM, MCP, and Agent protocol concerns separated behind shared routing,
  credential, and observability foundations

The current Go module path is `github.com/agent-guide/agent-gateway`.

Related extension design notes live in `docs/` when a topic needs more detail
than this architecture overview. The ConfigStore architecture and technical
specification is documented in
[configstore-architecture.md](configstore-architecture.md). The gateway bundle
schema, YAML encoding/decoding and local validation live in
`pkg/gateway/bundle` (package `bundle`); CLI apply/export execution lives in
`pkg/distribution/ctlcmd`. The YAML contract is documented in
[../design/gateway-bundle-yaml.md](../design/gateway-bundle-yaml.md). Protected
external SPI, reusable distribution entry points, and their designation gates
are defined by the
[Enterprise Extension Contract](../design/enterprise-extension-contract.md);
no current package is protected merely because it is exported.

## 3. Top-Level Architecture

The request path runs through four layers; memory remains a reserved subsystem:

```text
Client
  |
  v
HTTP handlers
  - Caddy adapters: http.handlers.agent_route_dispatcher, http.handlers.agent_gateway_admin
  - Standalone server: net/http handlers assembled by standalone/server
Dispatcher / protocol modules
  - agent_route_dispatcher.llm_apis.openai
  - agent_route_dispatcher.llm_apis.anthropic
  - agent_route_dispatcher.llm_apis.cc
  - agent_route_dispatcher with MCP enabled
  - agent_route_dispatcher with unified Agent ingress enabled
  |
  v
Shared gateway runtime
  - provider loading and resolution
  - credential loading and refresh-strategy registration
  - config store loading
  - llmroute, mcproute, and agentroute registries
  - virtual key lookup
  - credential manager
  - MCP runtime registry
  - Agent-owned ACP runtime/process manager
  - agent manager (Agent CRUD + immutable definition snapshot)
  - builtin ADK host (in-process materialization of builtin-runtime agents)
  - usage event pipeline (typed llm/mcp/acp/builtin/a2a events, spans, optional OTLP export)
  |
  v
External systems
  - upstream LLM providers (OpenAI / Anthropic / Gemini / DeepSeek / Qwen / Zhipu / OpenRouter / Ollama / Codex / Claude Code)
  - upstream MCP connectors
  - local ACP agent or adapter processes (codex, opencode)
  - remote HTTP agents registered by Agent Card URL and reached through common
    `/turn` translation or governed native A2A Protocol 1.0 JSON-RPC
  - SQLite config database and usage event tables
  - optional OpenTelemetry collector (metrics.otlp span export)
```

Builtin-runtime agents live inside the shared runtime layer (the builtin ADK
host), not in the external systems row: their inner model and tool calls
resolve through the same route and service registries as any other traffic, so
no external agent process is involved. See
[Builtin Agent Runtime](../design/builtin-agent-runtime.md) for the
authoritative runtime design.

## 4. Main Components

`pkg/agent/execution` defines the common Agent execution contracts and shared
run, permission, identity and event sequencing mechanisms. It has no concrete
runtime dependencies. `Agent.runtime` selects the execution mechanism and its
configuration; the field remains `runtime` in persisted and API definitions.

Concrete ACP, builtin and HTTP adapters, including the single HTTPRuntimeManager,
live in `pkg/agent/runtimebackend`. This package depends on Agent contracts and
lower runtimes and has no dependency on the Gateway root. Its `Assemble` function
creates one owned runtime Set from explicit application capabilities and shared
run/permission controls; Gateway Bootstrap delegates registration to that assembly. Trusted client identity
rules are shared there; ACP ownership and HTTP execution claims remain distinct.

### 4.1 `caddy/gateway/`, `standalone/server/`, And `pkg/gateway/`: Runtime Assembly And Backbone

Provider and route resolvers share `internal/configresolve`, which provides
generic config decoding, fingerprinting, and versioned materialization caches.
Domain-specific validation and runtime resolution remain in `pkg/gateway`.

The `caddy/gateway.App` type is the root Caddy app module with module ID `agent_gateway`. The standalone daemon in `standalone/server/` assembles the same core runtime services without depending on a Caddy app lifecycle.

The thin `cmd/agw`, `cmd/agwd`, and `cmd/agwctl` mains retain edition-specific
imports and delegate to public entries under `pkg/distribution/{caddycmd,daemoncmd,ctlcmd}`.
Both server mains supply `distribution.CommunityRuntime()` metadata, while CLI
supplies its validation projection. These snapshots describe explicit linking;
registries are validated at assembly, and manifests are available through the
commands and `GET /admin/manifest`.
Daemon and CLI constructors create fresh Cobra trees without loading dotenv.
Their process runners load `.env.local` before `.env` with shell values taking
precedence. Daemon signal handling is installed only when serving. Caddy delegates
its command construction, signal handling and process exit to upstream Caddy.
CLI command implementations and instance state live in `pkg/distribution/ctlcmd`.
Both server assemblies accept public `distribution.MetricsConfig` values and
adapt them to internal usage configuration during bootstrap.


Its responsibilities are:

- Provision the configured config store
- Load static provider configs and instantiate runtime providers through the provider registry
- Initialize the credential manager
- Configure the external request-time credential refresh command
- Restore persisted credentials from storage
- Build route loading and provider resolution dependencies
- Construct the shared `pkg/gateway.AgentGateway` runtime used by HTTP handlers

The app owns both:

- statically configured routes from the Caddyfile
- dynamically persisted route and provider records from the config store

Static route limitation:

- Caddyfile routes expose explicitly declared concrete/logical models
- logical-model routes are configured through the Admin API and config-store-backed workflows

This is the key design choice in the project: transport adapters are intentionally thin, `internal/serverassembly` constructs the shared credential/scheduler and usage services for both `agw` and `agwd`, and `pkg/gateway` owns the reusable gateway services. Each host owns its returned service handles. The same assembly package carries the process-scoped Caddy distribution snapshot through `InstallCaddyAssembly`/`CurrentCaddyAssembly`; standalone and CLI pass their distribution assembly explicitly. The common lifecycle stops Gateway producers, drains usage and then closes the storage connection with a bounded, idempotent shutdown; see [server service assembly](../design/server-assembly.md). Usage construction borrows the configuration database; SQLite sink initialization failure preserves serving with an in-memory pipeline and no historical query, Prometheus or OTLP service.

### 4.2 `caddy/dispatcher/` And `pkg/dispatcher/`: Protocol Ingress

The `caddy/dispatcher/` package registers the `agent_route_dispatcher` Caddyfile directive. It adapts the reusable `pkg/dispatcher` runtime and accepts dispatcher-local LLM API protocol modules:

```caddy
agent_route_dispatcher {
    llm_api openai
    llm_api anthropic
    llm_api cc
    mcp
    agent
}
```

The HTTP handler is `http.handlers.agent_route_dispatcher`, and it loads LLM protocol handlers from:

- `agent_route_dispatcher.llm_apis.openai`
- `agent_route_dispatcher.llm_apis.anthropic`
- `agent_route_dispatcher.llm_apis.cc`

The dispatcher bounds LLM request bodies before protocol execution, defaulting
to 16 MiB. Caddy's `max_llm_request_body_bytes` handler setting and standalone
`--max-llm-request-body-bytes` configure the same runtime option; zero selects
the default and negative values are invalid. The limit covers the complete
received JSON body, including `count_tokens` requests. Known oversized lengths
fail before reading; bounded readers enforce unknown lengths. Oversized bodies
return 413 before Provider execution. The setting is host-owned and does not
read ConfigStore on request paths or alter other protocol/Admin limits.

The `anthropic` and `cc` handlers are thin sibling ingress profiles over the
shared `pkg/dispatcher/llmapi/anthropicmsg` Messages core. The core owns parsing,
conversion, response lifecycle, and SSE content-block ordering. The `cc`
profile's declared ingress difference is its local `count_tokens` estimate
shim; provider authentication and Claude Code fingerprint shaping remain in the
provider layer.

The dispatcher options `mcp` and `agent` enable MCP and Agent ingress. The
dispatcher delegates to three internal packages after resolving the typed route.
The `internal/mcp` package handles JSON-RPC requests and notifications through
the Connector Manager and the shared MCP tracking registry. The `internal/at`
package handles Agent Turn Protocol operations through the target runtime
backend. The `internal/a2a` package serves the Agent Card and proxies native
JSON-RPC requests through the HTTP Agent runtime. A2A dispatch and admission
share one endpoint matcher, and the A2A JSON-RPC POST endpoint requires the
route's ordinary VirtualKey and rate-limit checks.

The runtime dispatcher in `pkg/dispatcher` asks the shared gateway route manager
to match the HTTP request against `match_policy`. It applies VirtualKey and
rate-limit admission where required and starts a shared interaction span. LLM
and Agent dispatch strip the matched path prefix before protocol endpoint
matching. MCP handles HTTP POST across the matched route without a second
endpoint match. LLM protocol parsing and request requirement derivation precede
target and credential selection. Locally served LLM operations skip provider
resolution.

This separation is deliberate:

- API compatibility stays transport-focused
- route policy stays centralized
- provider selection can evolve independently from HTTP parsing

### 4.3 `caddy/admin/` And `pkg/admin/`: Operational Control Surface

The `caddy/admin/` package registers `agent_gateway_admin` with module ID `http.handlers.agent_gateway_admin`, and delegates request handling to the reusable `pkg/admin` runtime package.
Its endpoint registry delegates to Provider, VirtualKey, Agent, credential, route
and metrics adapters. Metric parsers share bounded limits and allowlist extraction;
each protocol keeps its own filter dimensions, concrete query and result DTO.
Reference protection and atomic business operations belong to application managers.

`pkg/admin/client/` provides the Admin HTTP client (`package client`), used by
`pkg/distribution/ctlcmd` and integration tests with the import alias `adminclient`.
Its response types reuse DTOs from `pkg/admin`; server handlers do not depend on
the client package.

Today it exposes working endpoints for:

- health
- provider CRUD
- LLM route CRUD
- MCP connector CRUD
- MCP route CRUD
- unified Agent route CRUD
- virtual key CRUD
- credential list/get/delete
- MCP connector discovery and execution endpoints
- MCP dispatcher runtime inspection endpoints
- ACP runtime inspection and operator escape-hatch endpoints
- metrics summary, event, timeseries, breakdown, and Prometheus exposition endpoints

The `/admin/agents` family provides CRUD, unified AgentRoute CRUD,
workspace/activity/usage/interactions/resources/health, runtime capabilities,
exact-run list/cancel, one-shot permission list/decision, and capability-gated
session/transcript reads. ACP, builtin, and HTTP runtimes enter through
Agent Turn Protocol routes (`kind=agent`, `protocol=at`). HTTP Agents may
also use native A2A (`protocol=a2a`). SQLite store registration updates old
AgentRoute protocol values before the route snapshot is loaded.

This makes the admin package the control-plane entrypoint for LLM, MCP, ACP,
agents, and metrics inspection. The memory namespace is reserved for future
APIs. Consumer runtime APIs scoped by route and VirtualKey, such as
turns, permission decisions, session listing, and transcript replay, stay
under the dispatcher route prefix rather than under `/admin/acp`.

### 4.4 `pkg/llm/provider/`: Provider Abstraction

Providers implement a shared interface:

```go
type Provider interface {
    Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error)
    StreamChat(ctx context.Context, req *ChatRequest) (*schema.StreamReader[*schema.Message], error)
    ListModels(ctx context.Context) ([]ModelInfo, error)
    Capabilities() ProviderCapabilities
    Config() ProviderConfig
}
```

Important characteristics:

- the interface is intentionally small
- chat and stream are first-class
- model listing is supported
- embeddings are optional through `EmbeddingProvider`
- providers expose capability metadata and runtime config
- logical-model resolution filters provider-model capabilities for generic
  request needs such as client tools, and performs generic set inclusion over
  AST-derived protocol requirements and provider-type atomic features before
  credential selection
- protocol-native request/history/response state crosses provider and eino
  boundaries through scoped `ProtocolState` envelopes. Registered dialect
  codecs fold transport-only response bodies and SSE events into replayable
  history, while the served candidate's atomic features select validated native
  response relay without mutating the caller's logical model

Built-in providers:

- `openai`
- `anthropic`
- `claudecode`
- `codex`
- `gemini`
- `ollama`
- `openrouter`
- `deepseek`
- `zhipu`
- `qwen`
- `grok`

The provider layer uses shared helpers for HTTP client construction, auth/header injection, and OpenAI-compatible behavior. The design keeps provider implementations narrow while still allowing provider-specific behavior.

### 4.5 Credential Lifecycle

`pkg/credential` owns registration, persistence, selection state, expiry
detection, and the generic external refresh-command transport. Agent Gateway
contains no provider-specific token refresh implementation.

Interactive OAuth login is deliberately outside the gateway binary. The
separate `agw-auth` tool performs browser, PKCE, callback, or device flows and
registers the resulting `oauth_token` through `/admin/credentials`. Before
an upstream request, the gateway invokes the configured external refresh argv
when a selected credential is close to expiry and persists the returned token.

Upstream provider credentials and gateway caller VirtualKeys remain separate concerns.

### 4.6 `pkg/configstore/` And `caddy/configstore/`: Persistent Control Data

The default config store backend is `agent_gateway.config_store_backends.sqlite`.

It persists:

- provider configs
- route definitions of all three kinds in one `routes` store
- virtual keys
- upstream provider credentials
- ProviderModels and LogicalModels
- MCP and HTTP API connector definitions
- Agent definitions (including inline ACP runtime config)
- custom ACP launcher definitions
- linked-module extension envelopes

SQLite is the only storage backend that is provisioned end-to-end today.
`internal/observability/persistence/sqlite` owns all usage-table migrations,
writes, queries and retention. Assembly borrows the backend's generic Database
handle, so configuration and usage share one file/connection without ConfigStore
importing observability. The host closes the connection after usage drains.

`ConfigStoreBackend.Register(name, schema)` validates the schema, prepares
storage and caches the schema-bound `ConfigStore` returned by `Get(name)`.
Startup registers `providers`, `credentials`, `routes`, `virtual_keys`,
`provider_models`, `logical_models`, `connectors`, `agents`, `acp_launchers`
and `extensions`. Generic store interfaces and schema primitives live in
`pkg/configstore/`. Built-in schemas live in `pkg/configstore/schema/`.
ProviderModels use the `model_configs` table, and credentials use the
historical `cliauth_credentials` table.

The config store is important for one reason beyond persistence: it allows some route and provider updates to take effect dynamically without rewriting the entire Caddy config.

The selected eino-backed Chat providers share only execution plumbing in
`pkg/llm/provider/einochat`; vendor construction and native Responses remain
local. See [scoped chat execution](../design/provider-chat-execution.md).

### 4.7 Protocol Runtimes, Agent Composition And Reserved Memory

Current status:

- MCP and Connector runtimes
  - the official Go SDK supplies MCP protocol types and wire transports
  - `pkg/connector` manages `connectors`, shared admission and execution generations
  - `pkg/connector/mcp` owns MCP discovery, execution and upstream session reuse
  - `pkg/connector/httpapi` executes HTTP API tools through `pkg/connector/execution` contracts
  - builtin and custom factory tools retain Resolver/Lease identity and full outcomes through observation
  - internal MCP tool catalogs collect bounded complete pagination; ingress preserves client cursors
  - `pkg/gateway/mcproute/tracking` tracks in-flight requests and progress for the MCP dispatcher
  - `streamable_http`, `stdio`, and legacy `sse` are integrated upstream transports
- `pkg/acp/`
  - The `acp` settings in the single global `agent_gateway` block and
    standalone `--acp-*` flags configure the same gateway-wide pool.
    Defaults are 60 seconds idle, 12 processes per Agent and 32 across all
    ACP Agents. Agent, runtime and ACP fields are checked for duplicates
    regardless of case. The shared budget includes setup, pooled
    processes, transient readers and pending retirement. Exhaustion returns
    HTTP 429 before a new subprocess starts. On transient connections,
    initialization and session listing or replay share a 30-second deadline.
  - `Agent.runtime.acp.launcher` selects a deployment-owned executable and shared arguments. Optional `runtime.acp.args` appends Agent-specific arguments before the cwd flag. The backend resolves the combined command into `session.Config` before publishing the Agent.
  - one stdio ACP v1 client drives all launchers. The reserved names `codex` and `opencode` run `codex-acp` and `opencode acp --cwd <cwd>`. Both hosts load custom adapter launchers from `acp_launchers`. A launcher supplies the executable, its fixed startup arguments, and an optional cwd flag. Online Bundle apply publishes the affected ACP runtime configurations before applying Agents.
  - `GET /admin/acp/launchers` reads the published launcher inventory and identifies custom entries through `is_custom`. Bundle export includes the custom definitions.
  - the repository container build supplies `opencode`, `codex-acp`, and the
    Codex CLI. The default entry point uses Tini to forward signals to the
    gateway and reap orphaned ACP subprocesses.
  - the runtime driver handles `initialize`, `session/new`, `session/load`, `session/prompt`, full `session/update` parsing (`pkg/acp/session/acpupdate`: text, reasoning, tool calls, plan, usage, available commands, session info, mode, config options), route-scoped and Admin `session/list` and transcript replay (`session/load`) after ACP capability checking, model selection and `config_overrides` via `session/set_config_option`, and spec-correct fail-closed permission replies with an off-loop timeout
  - a continuation or transcript read closes expired idle writers for that Agent and session before opening a new connection
  - transcript replay starts on a transient connection. On a structured single-writer conflict, the manager exclusively reserves the matching idle writer for replay and cancels permission requests
  - each pooled instance caches the latest session metadata (config options, slash commands, title, mode, usage) from a lifetime updates subscription; the cache is replayed as snapshot events at every turn start and exposed through the runtime Admin inspection
  - the ACP backend drains unanswered permissions for the exact run when its stream ends, including after a native `permission_required` stop. Only cursor-owning backends save a new-stream continuation
  - prompt updates, cached metadata and transcript replay require a matching ACP `sessionId`
  - the runtime resolves symlinks in working directories and allowed roots before admission and uses the canonical directory as the pool key and subprocess cwd
  - both AgentRoute and Admin ACP session lists include the native `cwd` for transcript reads and continuation
  - runtime diagnostics expose the scoped pool `thread_id` accepted by `CloseThread` so operators can target one client thread
  - an explicit ACP session can move to a new thread name when the verified client, owner, configuration fingerprint, cwd and model match the idle instance
  - concurrent turns on a busy ACP scope receive HTTP 429. An explicit continuation also reserves the session by Agent and trusted client before process startup, across thread names
  - detached writers keep their Agent session busy through cleanup, including when a replacement reserves the same slot
  - fresh turns use the thread scope and report the newly issued session ID in usage, preserving existing explicit session bindings
  - ACP process slots are reserved through setup. A full pool can replace an idle, load-capable process on the same scoped thread, workspace, model and configuration generation for fresh turns and explicit restores
  - runtime hardening: `PATH` preflight, stderr capture, a setup-handshake timeout, an idle janitor, dead-instance eviction, `fresh_session`, scope rebind (a session-addressed turn adopts the thread's live instance instead of spawning a second process), and `CloseScope`/`CloseThread` teardown
  - permission modes `deny`/`auto_approve`/`interactive`: interactive requests follow the runtime capability's advertised continuation mode and common Agent permission controls
- `pkg/agent/`
  - the external agent control plane: the `Agent` model, `agents` store, unified `AgentRoute.agent_id` ingress, and runtime-neutral capability APIs
  - `pkg/agent/builtin/` is the in-process eino ADK host for `runtime.type = "builtin"` agents and executes behind the same AgentRoute contract as ACP
  - declarative nodes and custom factory dependencies open Agent-attributed LLM/MCP child spans; streaming usage retains each cumulative token field across partial snapshots
  - `/admin/agents/{id}/usage` includes builtin counts and latency grouped by turn/resume operation, excluding permission-expiry diagnostics; tokens remain in the attributed LLM groups
  - composes the protocol subsystems and observes them; the protocol packages do not depend on it
- `pkg/a2a/`
  - A2A Protocol 1.0 Card, JSON-RPC, client, and governed proxy primitives
  - used by the HTTP Agent translating backend and native A2A ingress; see
    [http-agent-architecture.md](http-agent-architecture.md)
- Memory
  - unimplemented storage/backend/embedder scaffolding has been removed
  - the Admin namespace is reserved for a future storage and retrieval subsystem
  - provider embedding APIs are independent of the Proposed Memory capability

Architecturally, MCP and ACP are active native runtime subsystems, and `pkg/agent`
is the active control plane that composes them. The builtin ADK host owns
in-process execution. Memory remains an unimplemented reserved capability; its
[design](../design/memory.md) does not describe a wired runtime subsystem.

## 5. Configuration Model

### 5.1 Static App Configuration

Static configuration lives in the global `agent_gateway` Caddyfile block:

```caddy
{
    agent_gateway {
        provider_types {
            openai
        }

        provider openai-main {
            provider_type openai
            ...
        }
        config_store sqlite { ... }
        route chat { ... }
    }
}
```

The parser currently supports:

- `provider <provider-id>`
- `provider_types { ... }`
- `config_store <name>`
- `route <id>`

Static route parsing is intentionally small right now. Supported route subdirectives are:

- `protocol`, `host`, `path_prefix`, and `method`
- `require_virtual_key [true|false]`
- `target model <provider-id> <upstream-model>`
- `target logical <name> <logical-model-id>`
- `target_policy models { ... }` with explicit model targets and credential-selection settings

Static configuration and Admin/Bundle management share the same model reference contract. Static definitions are read-only through Admin; conflicting static/dynamic model identities fail loading.

### 5.2 Dynamic Persisted Configuration

The stores listed in section 4.6 hold mutable operational configuration. All
route kinds share generic persisted envelopes keyed by route ID and tagged by
kind/protocol. VirtualKeys are keyed by ID with a unique index on the bearer key.

VirtualKey create and replacement requests reject null bodies and unknown
fields before decoding an omitted allowlist as unrestricted. Admin and Bundle
check duplicate fields using the same case folding as the JSON decoder.
Bundle decoding also checks each top-level field, so a second list cannot
overwrite an earlier `virtualKeys` list. Provider option keys remain case-sensitive.
The control-plane coordinator serializes VirtualKey grant writes with route
mutations. Deleting a dynamic route checks Agent references and removes its ID
from every affected VirtualKey in the same SQLite transaction as the deletion.
The manager reads the key inventory before any writes and verifies the final
inventory after revoking grants and deleting the route. After commit, it
publishes the updated keys before retiring the route.
Unchanged limiter policies retain their counters. An unrestricted key remains
unrestricted. A key that loses its last grant is disabled and carries
`route_grant_required: true` until an explicit grant names an existing route.
This prevents an empty allowlist from widening access on reactivation.

Startup refreshes manager snapshots. Requests match routes from those snapshots
and resolve typed runtime objects through materializers. Provider configuration
and instances are cached; manager mutations refresh cached configuration and
invalidate affected runtime instances. Ordinary request execution does not
reload stored records on each call. Administrative reads and explicit refresh
operations can access persistence; direct database edits do not synchronize
another process's in-memory state.

This produces a hybrid model:

- Caddy owns the long-lived process and module graph
- the config store owns mutable operational records

That is one of the core architectural decisions in the project.

## 6. Request Routing Design

### 6.1 Route Object

The generic persisted envelope is `routecore.RouteConfig` for every route kind. It contains `ID`, `Kind`, `Protocol`,
`Description`, `Disabled`, `AuthPolicy`, `MatchPolicy`, raw JSON `TargetPolicy`,
and timestamps. The JSON fields are `auth_policy`, `match_policy`, and
`target_policy`; there is no generic route-level `Policy` field.

LLM route JSON decoding rejects unknown fields, including nested match/auth fields.
An empty match is a catch-all; a misspelled `match` field is rejected.

Typed decoding produces `llmroute.LLMRoute`, `mcproute.MCPRoute`,
or `agentroute.AgentRouteConfig`; these same strongly typed values serve Admin
and runtime resolution. No separate empty runtime State or forwarding Config
object remains. Each typed value embeds target-free `RouteMetadata`, so raw JSON
and writable decoded targets cannot coexist. The manager publishes an immutable
matching table, and kind resolvers privately cache compiled targets by full content
fingerprint and return defensive copies. See [route generations](../design/route-generations.md). LLM targets select
explicit upstream bindings or LogicalModel references. MCP targets select a connector; Agent targets select
an Agent whose runtime definition chooses ACP, builtin, or HTTP execution.

LLM `LLMRoute.TargetPolicy` is a concrete `*RouteModelPolicy` that owns credential
selection and explicit model exposure. JSON decoding validates this concrete policy
directly, including the `type: models` discriminator, without interface dispatch.
`type: models` targets have a route-visible name and either
`kind: provider-model` with a concrete compound identity, or `kind: logical-model`
with `logical_model_id`. Routes cannot mix target kinds. ProviderModel routes
expose one Provider's models under their real upstream names (`name` defaults to
`upstream_model`; different aliases are rejected). Cross-provider selection and
aliases use LogicalModels, which own candidate references, strategy and fallback.
Concrete targets and logical candidates reference the upstream binding directly.
The gateway warms discovery for active bindings that lack configured capability
overrides at startup and after publication. Request resolution uses cached model capabilities.
Optional ProviderModel policies supply model-level enablement, capability
overrides and credential scope. Capability overrides on a logical candidate
apply field by field before candidate filtering. Failed configuration refresh
retains the last validated generation, and failed discovery retains the last
successful model facts. Referenced model deletion is rejected under the shared
control-plane coordinator, including disabled references.

Routes do not define a general timeout, retry, quota, or rate-limit policy.
Provider network configuration owns upstream timeouts and retry settings;
VirtualKeys own route access and per-kind rate-limit policies, enforced through
the configured admission backend. Candidate fallback belongs to the independent LogicalModel definition.

Matching prefers longer path prefixes, then a declared host, then declared
methods. Configuration publication rejects intersecting matches with identical
scores across every kind and static/dynamic source. Disabled routes participate
and reserve their space: matching one returns the disabled error rather than
falling back to a broader route. Native A2A ignores methods when matching so its
endpoint can return protocol-specific errors, while its declared methods still
affect specificity. Runtime ties return a deterministic error. Route mutations
serialize validation, persistence and publication; a failed Refresh keeps the
previous complete generation, and initial startup requires a valid generation.

### 6.2 Selection and Resolution

At startup, the runtime assembly layer builds:

- a route loader
- a provider resolver
- a virtual key store binding

Provider resolution currently combines:

- statically provisioned provider instances from the active runtime assembly
- dynamically decoded provider configs from the config store

The request path resolves a route-visible model name using the published catalog
and Provider configurations from both sources.

Provider config `options.compact` selects compatibility shaping. The parser
recognizes `cc`, `codex`, and `none`; application and validation depend on the
provider constructor. Codex applies `cc`; Claude Code applies `codex`. OpenAI,
Qwen, DeepSeek, Grok, OpenRouter and Zhipu apply `cc` to Chat construction and
accept but ignore `codex`. Anthropic, Gemini and Ollama ignore this option without
strict validation. This setting is distinct from route ingress protocol and ACP
runtime type; see the [support matrix](../design/provider-compatibility.md).

Chat Completions treats an explicit `function.strict` boolean as a request
requirement named `openai.chat.strict_tools`. The dispatcher attaches it to
both route selection and the request protocol state. Only the `openai`
provider advertises this feature. It sends the original ordered tool array
and tool choice for both streaming and non-streaming requests. Tools with
omitted or null strictness retain normal candidate selection.

Responses function namespaces are lowered at the provider execution boundary,
not in generic route selection. The Responses-via-Chat adapter automatically
uses immutable per-execution tool maps; native Responses keeps the original
structure unless `options.responses_tool_namespaces` is `flatten` (`openai`,
`grok`, `codex`). Deterministic bounded aliases distinguish namespace/name pairs
and unscoped functions. Tool choice and explicit call history use the same map;
ordinary output, SSE items and final response restore client identities.
Raw JSON is structurally patched so unknown fields survive and stale aliases
cannot bypass restoration. No provider-global mapping or session store is used.
Unsupported semantics are rejected before upstream execution; see
[namespace compatibility](../design/provider-compatibility.md#responses-tool-namespaces).

The Chat compatibility adapter separately lowers unscoped Responses custom tools
to functions accepting an `input` string. Its execution-local map restores custom
calls and explicit call/output history. Streamed JSON arguments are buffered
(at most 1 MiB per custom call), decoded, then emitted as custom input delta/done
events before item completion. Grammar tools are rejected by default. Provider
`options.responses_custom_tool_grammar: "prompt"` explicitly enables grammar
instructions without constrained decoding or validation; `reject` is the default.
Native Responses paths bypass this compatibility option.

Responses streams require a terminal event. EOF or `[DONE]` without one is a
truncated stream, even after valid partial output. The OpenAI ingress preserves
those deltas, emits an SSE error and records a failed interaction while retaining
the already committed HTTP status. Upstream `response.failed`,
`response.incomplete` and `error` events also record failure; a terminal event
without a final newline is still processed. Streams are never replayed after
partial output.

The Claude Code provider's Anthropic stream parser also dispatches a complete final
event at clean EOF without a trailing newline; transport read errors remain failures.

Chat Completions streams honor `stream_options.include_usage`: content chunks
carry `usage: null`, and a successful stream with upstream usage emits one final
usage chunk with `choices: []` before `[DONE]`. Without opt-in, usage is omitted.
Missing upstream usage is never synthesized; interrupted streams omit the success footer.

## 7. Data Flows

### 7.1 LLM API Request

The standard request path is:

```text
HTTP request
  -> agent_route_dispatcher
  -> match a generic route snapshot by host/path prefix/method
  -> validate virtual key if required
  -> apply the VirtualKey's configured route-kind admission backend
  -> select route protocol handler
  -> strip matched path prefix and parse the protocol request
  -> derive generic capabilities and AST-based atomic protocol requirements
  -> serve local operations without target/provider/credential resolution
  -> otherwise resolve an exposed ProviderModel/LogicalModel
  -> select credential and refresh expiring OAuth token when required
  -> resolve provider instance and execute the prepared operation
  -> write protocol JSON/SSE, including validated native relay when eligible
```

The important design property here is that compatible ingress is separated from route policy and from provider implementation.

### 7.2 MCP Request

The MCP request path is now:

```text
HTTP request
  -> agent_route_dispatcher with mcp enabled
  -> match MCPRoute by host/path prefix/method
  -> validate virtual key if required
  -> apply the VirtualKey's configured MCP admission backend
  -> validate the JSON boundary and decode JSON-RPC with the Go MCP SDK
  -> register in-flight request in pkg/gateway/mcproute/tracking
  -> resolve target connector
  -> initialize or reuse the SDK client over Streamable HTTP, stdio, or legacy SSE
  -> invoke discovery or execution method on upstream MCP connector
  -> map notifications/cancelled and notifications/progress into runtime state
  -> translate upstream result into JSON-RPC response
```

### 7.3 Admin Mutation

For a route or provider change:

```text
HTTP admin request
  -> agent_gateway_admin
  -> domain manager validation and applicable reference protection
  -> persist through the schema-bound config store
  -> update manager snapshot and invalidate affected runtime materialization
  -> subsequent requests resolve from the updated in-memory configuration
```

This is why the project can support operational changes without treating the Caddyfile as the only mutable state.

Standalone startup Bundles provide static Providers, ProviderModels,
LogicalModels and LLM routes. Admin and online Bundle apply manage Agents and
Agent/MCP routes in the configuration store.
Provider options decode numbers as `json.Number` across SQLite, Admin and
Bundle, preserving numeric precision in exported configurations. Generic
capability settings and DeepSeek integer options accept integral decimals
and exponents.

The application coordinator in `pkg/gateway/controlplane.go` attaches mutation
guards to composed managers, so direct calls, Admin and Bundle use the same
reference checks. It serializes Provider/Route/model and credential ownership
mutations; Agent mutation acquires its own write lock before coordination.
Provider deletion rejects remaining LLM routes and Provider credentials and
removes the Provider plus all of its ProviderModels in one SQLite transaction.
Readback precedes commit; cache retirement follows commit and fences in-flight
model discovery. Backends without transactions cannot perform this atomic
deletion. Persistence and runtime snapshot publication remain separate facts;
Agent write/readback uses a single-family SQLite transaction. Uncertain commit
or publication outcomes record process-local pending operations, retain the
validated snapshot and block new execution/conflicting writes for that resource.
The mutation status/recover endpoints reverify persisted facts without replaying
writes; failed recovery backs off 1–30 seconds. Shipping Agent adapters also
reject previously captured definition versions after replacement. Both HTTP
paths use the same pending gate. See
[mutation recovery](../guides/configuration-mutation-recovery.md).

Offline recovery is separate from serving: `internal/configrepair`, exposed
through `scripts/repair-architecture-config`, inspects raw SQLite records and
static configuration without bootstrap. It can export a validated SQLite repair
batch from stored configuration and operator-supplied choices. Stopped-service
repair batches back up first, validate references and persisted readback, and
commit together.
See [configuration recovery](../guides/architecture-config-recovery.md).

### 7.4 External CLI Login

```text
agw-auth login
  -> resolve the target model gpt-4.1 through gpt-4.1 the Gateway Admin API
  -> run the interactive provider OAuth flow locally
  -> POST the resulting oauth_token to /admin/credentials
  -> Gateway selects and refreshes that credential on model requests
```

The Gateway has no authenticator configuration or login-session endpoints.

## 8. Current Implementation Boundaries

The current implementation includes:

- Caddy app provisioning
- standalone server assembly
- provider module loading
- request-time OAuth credential refresh
- SQLite config persistence
- provider CRUD
- route CRUD
- MCP connector CRUD
- MCP route CRUD
- virtual key CRUD
- credential inspection and deletion
- OpenAI-compatible and Anthropic-compatible ingress handlers
- MCP dispatcher, upstream discovery, upstream execution, and runtime inspection
- unified Agent control-plane CRUD and AgentRoute dispatch across ACP, builtin,
  and HTTP runtimes
- translated HTTP Agent `/turn` execution and governed native A2A ingress
- SQLite-backed usage metrics summaries and recent interaction event inspection,
  including unified AgentRoute dimensions and typed ACP/builtin/A2A persistence;
  Agent ingress carries direct `agent_id`, `run_id`, and `runtime_type`.
  SQLite and the ACP metrics API store and query the recorded launcher by
  `launcher_id`. The unified interaction event listing filters ACP and
  builtin events by their recorded `permission_request_id`.
- bounded-label Prometheus counters grouped by `route_kind` and `runtime_type`
- OTLP span export of usage events to an OpenTelemetry collector (opt-in via the `metrics.otlp` config)

The following surfaces are reserved or intentionally unsupported:

- memory admin APIs
- full upstream progress relay back to MCP clients
- full memory retrieval and writeback in request path
- the Gateway Request Pipeline for synchronous, request-bound LLM/MCP/transform
  composition is not implemented. Durable Project/Team/Agent workflows,
  scheduling, human approval, and multi-Agent DAGs belong to an upper-layer
  workbench and an external engine such as Temporal; its Workers call the
  gateway data plane. See
  [Gateway Request Pipeline And External Orchestration](../design/request-pipeline.md).
- richer static Caddyfile route syntax for all route fields

## 9. Extension Points

The codebase is designed to be extended in a few stable ways:

### 9.1 New Provider

Implement `provider.Provider` in `pkg/llm/provider/<name>`. If the provider should also be available in the gateway binaries, link the runtime package from `cmd/agw/main.go` and `cmd/agwd/main.go`.

This is the most mature extension path in the project today.

### 9.2 New OAuth Credential Source

Add both interactive login and provider-specific refresh support to the
external `agw-auth` project. The login result declares `refresh_name` for the
external tool's internal dispatch plus expiry and `refresh_expiry_delta`
metadata for request-time renewal.

### 9.3 New Config Store

Add a store creator factory through `pkg/configstore.RegisterConfigStoreFactory(...)`. If the backend should be available in Caddy config, add a Caddy adapter under `agent_gateway.config_store_backends.<name>`.

A backend-specific creator should implement `pkg/configstore.ConfigStoreCreator`. The shared `pkg/configstore.Backend` implements `pkg/configstore.ConfigStoreBackend`: `Register(name, schema)` validates and caches a schema-bound store from the creator, and `Get(name)` returns the cached store.

This path exists architecturally, but SQLite is the only end-to-end store currently exercised by the main runtime.

### 9.4 Agent Runtime Composition

The `pkg/agent` control plane composes the LLM, MCP, ACP, HTTP, builtin, and
metrics subsystems. It manages agent identities and runtime-specific
configuration, governs declared resources, and observes sessions, usage, and
call chains. It does not own an Agent's internal reasoning loop. See
[Agent Control Plane](../design/agents-control-plane.md).

The execution boundary for ACP and builtin turns is one
turn-first `agentexecution.Backend` layer registered by `AgentGateway`. The
gateway-owned adapters execute through one run sequencer behind a unified
`AgentRoute.agent_id` relationship. There is no unbound ACP ingress or
runtime-specific public route family. HTTP Agents execute through the same
Agent Turn Protocol (`at`) `/turn` ingress and a Path B backend translating to A2A
Protocol 1.0 JSON-RPC via `pkg/a2a`. The same HTTP Agents can expose native
governed A2A JSON-RPC through `protocol a2a` Path A routes, including a
gateway-owned Agent Card, VirtualKey admission, credential replacement, and
bounded JSON/SSE forwarding. See [HTTP Agent Runtime](../design/http-agent-runtime.md).
Upper-layer Workflow Workers call the same AgentRoute/turn boundary while
their external engine owns durable business state, retry, scheduling,
approval, and DAG semantics. Gateway Request Pipelines deliberately exclude
an `agent` step. See
[HTTP Agent Runtime Architecture](http-agent-architecture.md) and
[Gateway Request Pipeline And External Orchestration](../design/request-pipeline.md).

ACP service is no longer a first-class product/config object.
An ACP Agent owns its execution config under `Agent.runtime.acp`, and
`agent_id` directly owns the ACP process pool, sessions, permissions, runtime
diagnostics, and attribution. Native `/admin/acp/runtime` diagnostics remain
Agent-keyed.

Agent Turn Protocol reads up to 4 MiB for `/turn` and `/permission`.
Larger bodies return HTTP 413 before runtime dispatch, including requests
without a declared length. Agent Turn Protocol metrics use the terminal outcome after SSE starts.
An error or cancellation retains the committed HTTP status and records
`success=false` with the normalized error type. A delivered permission
interrupt remains a successful segment. The sequencer fills missing terminal
session and request IDs from that segment’s session event, preserving any
new approval ID supplied by the runtime.

#### Builtin execution

The backend passes the admitted definition to `Host.ServeDefinition`.
Each fresh or resumed segment has its own deadline. The Agent validator
rejects turn or approval timeouts outside the nonnegative whole seconds
representable by `time.Duration`. Zero selects the default. Both paths share
session serialization, per-Agent concurrency accounting across graph
generations and terminal error mapping. A segment deadline during model
execution produces a terminal `backend_timeout` error even when the provider
loses the timeout cause. Exact-run cancellation interrupts
session waits and graph construction. Once the runner starts, cancellation
propagates recursively through ADK. Cold builders coalesce by Agent,
canonical definition fingerprint and Connector generation. Each model call
resolves the published route with its actual streaming and tool requirements.
The Host retains the routing managers from bootstrap. It can finish a live
lookup while gateway shutdown holds the lifecycle lock and waits for turns.
The four-level topology limit includes the root and implicit single leaves.
Child and role models inherit as a unit. Explicit overrides require a route
ID. The ordinary loop default is 10 rounds. Retry-enabled graphs withhold
deltas until an attempt succeeds.

Sessions bind the route, VirtualKey, Agent and runtime. The dispatcher binds
the selected VirtualKey's digest privately to the Agent Turn Protocol request.
Recreating a key under the same ID gives the caller a new session scope.
Usage and attribution retain only the management ID. Metadata edits retain
history. Runtime changes retire it. The root ADK history after summarization
is committed on successful completion. History retains whole turns within
200 messages and 4 MiB. Writes and stored loads reject unknown and duplicate
fields within `runtime.builtin` before applying defaults. This includes
repeated policy names with different capitalization. The same duplicate
check covers the enclosing `runtime` and `builtin` fields and the Bundle
`agents` list. ACP environment keys remain case-sensitive. Omitting the
permission mode enables automatic approval. Connector tool selections reject blank entries
before materialization. An omitted or empty list selects the whole catalog.
Each Connector Lease gates execution before opening
its usage span, including custom factory calls. The broker owns decisions,
expiry and one-shot resume. Admin rejects null bodies and unknown or
repeated decision fields before contacting the broker. AT checks duplicate
fields across the builtin turn envelope and in ACP permission decisions.
The Host owns private ADK checkpoints and pins
sessions by approval round. Public request and action IDs rotate at each
interrupt. Resume checks declared LLM route fingerprints before any tool runs.

When an ACP or builtin Agent leaves service, its definition listener captures
the old run IDs and pending approvals before publishing the replacement.
Cleanup uses those identities after publication. Admin handlers leave that
work to the manager, so cleanup cannot cancel a new run under the same Agent
ID. In-flight turns can drain across edits to a live builtin graph.

## Linked module configuration

Distribution entries freeze `Assembly.Modules` and separately linked
`Assembly.Factories` into an immutable extension registry. All three binaries
expose `manifest`; the CLI projects validation roles, and both servers expose
`GET /admin/manifest` beneath the Admin mount. Caddy receives process-owned
assembly from its executable entry; standalone passes it explicitly.

`pkg/extension.Manager` loads envelopes only from the schema-bound `extensions`
store on the existing backend. Internal extensions are independent of Caddyfile;
Caddyfile configures the Caddy host and bootstrap connections. Admin API and
Bundle apply manage extension configuration; Caddy JSON and standalone static
Bundles reject extension configuration. Mutations validate and prepare one
complete dependency generation, persist the target envelope, and publish in
memory. Leases retain old resources until drain or the five-second retirement
budget. Config, manifests and Admin responses preserve secret-reference tokens.
Only preparation receives resolved values. `pkg/admin` owns envelope CRUD and
assembles immutable `Factory.AdminRoutes` under each literal module namespace.
Prepared resources implement `AdminContributor` and receive only cloned config,
logger, attribution access and owner-scoped event publication bound to the
original trusted request identity. The handler holds
a generation lease, linking request cancellation to resource retirement. All
Admin routes share full-body 4 MiB checks (413), reject compression (415), and
use generic JSON panic responses. Outer deployment authentication, CORS and
logging apply equally to contributed routes in Caddy and standalone mode.
Module health uses the same extension manager; shutdown drains/cancels handlers
before resource closure in reverse dependency order.


## Shared LLM dependencies

LLM routes are shared dependencies: multiple Agents may reference the same
`routes.llm_route_ids` entry, including Builtin runtime model references. The
reference does not grant data-plane access or establish a unique owner. Agent
entry routes continue to target one Agent and retain their VirtualKey policy.
Builtin inner LLM events carry the executing Agent identity. Direct LLM traffic
without trusted Agent execution identity remains route-level usage, even when
only one Agent references that route. Per-Agent queries never recover LLM usage
from current route references; historical untagged LLM events remain route-level
history. Exclusive MCP references retain only an untagged MCP history fallback;
that fallback cannot include events stamped for another Agent. Removing an Agent
does not remove its shared LLM route. Admin deletion checks all Agent references
and rejects in-use LLM and MCP routes. The reference check and deletion hold the
Agent manager mutation lock through deletion; Agent Create/Update validate resource
route existence and kind under that same lock. Write-time route fallback runs
only for untagged MCP traffic. Shared-route changes affect all consumers.

Admin writes, stored loads and offline replacements use `agent.DecodeDefinition`
to reject unknown and duplicate fields in the Agent and its nested structs.
Bundle decoding applies the same checks. The decoder stays separate from
the Agent type so Admin response views can embed it alongside runtime status.

Agent updates validate all retained resource route references. If a route was
removed outside the Admin API, the Agent resources endpoint exposes the dangling
reference with `exists=false`; an update must remove or replace that reference.
Resource-route validation does not block Agent deletion.
The Admin resource PUT replaces both `routes` and `resources`. Before calling
the Agent manager to update them, the handler rejects null bodies, unknown
fields and repeated fields using case-insensitive name matching.

Agent Resources describe management relationships. Connector declarations are
strong dependencies: they require existing connectors and block their deletion,
including disabled Agents. They also constrain builtin tool definitions; ProviderIDs and VirtualKeyIDs do not add a
cross-runtime authorization layer. Daily budgets are unimplemented: non-null
`policy.budget` is rejected, including empty objects. Agent
`policy.max_agent_depth` is checked only by the builtin host, independently of
the process metrics depth guard on incoming dispatcher `X-Agent-Depth`.
The host counts both declared children and the default `deep` general-purpose
child when enforcing the limit and recording model and Connector usage.

## Trusted attribution and public events

Both runtime assemblies inject exact `AttributeKeys`, an optional trusted
`AttributionProducer`, and linked-module `EventSinks` through `distribution.Assembly`.
They are code-owned callbacks and values, excluded from manifests/configuration.
A fresh sink factory runs for each server lifecycle. Unknown or duplicate sink
owners fail assembly; failed initialization disposes previously created sinks.

`pkg/attribution` copies bounded subject, tenant and correlation values into and
out of request context. A validated VirtualKey establishes `virtualkey:<id>` as
the default subject and supplies no tenant. The dispatcher stamps selected
route/Agent and normalized trace/span/parent identities; runtime dimension changes
update run and child correlation while retaining trusted identity. Raw client
identity/tenant headers have no effect. Producer errors, panics and invalid optional
values fall back to core correlation rather than exposing their diagnostics.

`pkg/event` contains only v1 `limiter.admission` and `extension.mutation` DTOs.
Extension PUT/DELETE success follows persistence/publication; failure contains
an enumerated reason. Configured limiter admission emits allow/deny/degraded, with bounded unavailable
reasons and actual backend owner IDs. Policy/backend resets emit `state_reset`.
Prompts, arbitrary diagnostics, configs, credentials and secret-reference tokens
have no DTO field. Validation includes the 16 KiB encoded JSON bound.

The existing observability pipeline publishes those DTOs through one bounded
transport worker per external sink; internal SQLite/Prometheus/OTLP usage stays
on the existing accounting path. Slow/failing external sinks are isolated. Queue
full drops the newest event; accepted events are FIFO, without retries or replay.
Flush inserts a barrier; Close rejects new events, drains and flushes/closes once
with a shared five-second maximum budget. That deadline cancels active callbacks;
a stuck callback is unhealthy and cannot hold process teardown past the deadline.
No goroutine is created per production write. Metrics include rejection counts and
sink health in registration order, along with combined drop/failure counters.
Standalone and Caddy report sink shutdown failures through their execution lifecycle.


### VirtualKey admission backends

The dispatcher performs one context-bound admission after VirtualKey validation
and interaction setup, before LLM/MCP/Agent protocol dispatch. The domain-owned
`pkg/gateway/virtualkey/limiter` SPI receives value policies and opaque per-key,
per-dimension generations, never bearer values. Memory is the Community default.
The schema-1 `online.agentguide.community.limiter` envelope selects a linked,
configured `LimiterProvider` dependency; preparation resolves its backend type
and validates health before activation. Both Caddy and standalone use this wiring.

Admission uses a current generation lease and prepared connection handle. Key
metadata writes, unchanged dimensions and unrelated extension refreshes preserve
quota identity; changed policies, key deletion/reset and backend authority/config
changes retire it. StatefulResource reconciles only unpublished candidate identity,
with monotonic Snapshot.Sequence fencing. New authorities start full buckets;
quota storage survives connection-handle replacement. No request reads storage,
discovers a module, resolves its factory or retries uncertain consumption.

The default 100 ms budget accepts 1–1000 ms and is capped by the request deadline.
Exhaustion is 429 with rounded-up Retry-After; failures/timeouts are bounded
503 limiter_unavailable. Explicit open mode allows degraded traffic; caller and
retirement cancellation, retired-policy errors or shutdown cannot bypass a hard limit. Unlimited
classes skip backend calls. Admission counters use only dimension, outcome and
bounded backend type; external event sinks receive sanitized admission/reset DTOs
through the existing pipeline. Gateway shutdown stops/cancels admissions and
shares its five-second deadline with extension resource retirement.


The external assembly workflow is documented in the
[custom distribution guide](../guides/custom-distribution.md). The
[v0.7 release notes](../releases/v0.7.0.md) enumerate the designated compatibility
symbols. Linked configuration and Admin lifecycle alone do not add data-plane
interception; additional domain seams and their ownership are
[Proposed](../design/enterprise-extension-contract.md#12-domain-extension-coverage-and-ownership).

## Connector execution

Connector configuration, MCP session adapters, HTTP tool execution and the
builtin bridge live in `pkg/connector`. See [Connector runtime](connectors.md)
for generation leases, credential ownership, egress policy, observation and
the current publication boundary. MCP publishing targets use `connector_id`;
Agent declarations use `resources.connector_ids`.

Host `connector_egress` defaults to trusting administrator-configured HTTP(S)
destinations. Optional `public_only` mode restricts HTTP API and MCP HTTP/SSE to
public HTTPS 443 plus exact origin exceptions, with shared DNS and peer checks.
MCP stdio remains outside network policy. No HTTP-only policy file is used.

Connector identity is `id` (immutable, case-sensitive) plus `name` (editable,
non-unique display text), with no separate slug. Display renames preserve
references; Connector updates reject a different ID in the request body.

Connector execution edits/deletion reject Agent/MCPRoute references and active or
queued calls/discovery/initialization, including direct manager and Refresh paths.
Name/description edits preserve execution generations and MCP sessions. Revocation
remains available. Dormant old handles reject changed execution generations;
shutdown cancels work and waits within the host budget with inspectable errors.
Builtin definition retirement removes stale graphs and permission checkpoints
without reference-counting immutable configuration memory.

LLM `GET /v1/models` lists the matched route’s exposed model names directly from its published policy. Listing requires neither a default model nor Provider, catalog, credential or discovery resolution.
