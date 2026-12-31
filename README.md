# Agent Gateway

[English](README.md) | [简体中文](README.zh-CN.md)

> Run and govern Codex, OpenCode, A2A agents, LLMs, and MCP tools through one
> self-hosted gateway.

Agent Gateway lets teams expose compatible existing agents as authenticated
internal APIs and gives their model and tool traffic the same control point for
routing, credentials, limits, configuration, and telemetry. Run Codex or
OpenCode through ACP, connect remote A2A Protocol 1.0 agents, host
configuration-defined builtin agents, and expose OpenAI-, Anthropic-, Claude
Code-, and MCP-compatible endpoints.

`agent-gateway` is the Apache-2.0 gateway engine behind
[AgentGuide](https://agentguide.online). It governs agents from the outside; it
is not an Agent framework or a durable workflow engine.

[Website](https://agentguide.online) · [Documentation](docs/README.md) ·
[Install](docs/guides/install-release.md) ·
[Evaluated capabilities](docs/reference/capabilities.md) ·
[Releases](https://github.com/agent-guide/agent-gateway/releases) ·
[Support](https://github.com/agent-guide/agent-gateway/issues)

The [v0.8.0-preview.5 prerelease](https://github.com/agent-guide/agent-gateway/releases/tag/v0.8.0-preview.5)
provides source archives only. Read the
[release notes](docs/releases/v0.8.0-preview.5.md) and
[upgrade instructions](docs/guides/upgrade.md) before evaluation.
The download examples below use stable v0.7.3. Previews leave `latest` unchanged.

For offline configuration inspection and explicit repairs without Admin, see
[configuration recovery](docs/guides/architecture-config-recovery.md).

Go callers can use the Admin HTTP client at `github.com/agent-guide/agent-gateway/pkg/admin/client`
(`package client`, conventionally imported as `adminclient`).

LLM routes expose upstream model bindings and LogicalModels through explicit
`model_targets`. Upstream bindings require a Provider and a model name. Removed Provider-only targets require offline conversion with
an explicit model allowlist.

Agent budgets are not enforced. Non-null `policy.budget` values are rejected;
explicitly remove existing budgets before loading the configuration.

Provider deletion requires detaching LLM routes and removing/rebinding its
credentials. Its ProviderModels are cleaned up in the same SQLite transaction.

For unconfirmed online writes, inspect `GET .../{id}/mutation` and use
`POST .../{id}/recover`; see [mutation recovery](docs/guides/configuration-mutation-recovery.md).

`GET /v1/models` returns only the selected route’s exposed model names, without upstream discovery or a required default model.

## Try it without a provider key

The shortest supported evaluation path needs Docker Engine with Compose v2,
`curl`, and `tar`. It downloads a checksummed Compose project, starts the
gateway and a deterministic development fixture, applies a Bundle, and sends
governed Agent requests. It needs no repository checkout, local Go toolchain,
or LLM provider credential.

```sh
curl -LO https://github.com/agent-guide/agent-gateway/releases/download/v0.7.3/agent-gateway-first-run-v0.7.3.tar.gz
curl -LO https://github.com/agent-guide/agent-gateway/releases/download/v0.7.3/SHA256SUMS
```

Verify the archive on Linux:

```sh
grep 'agent-gateway-first-run-v0.7.3.tar.gz' SHA256SUMS | sha256sum -c -
```

On macOS, use `shasum -a 256 -c -` instead of `sha256sum -c -`. Then start
the project and run the smoke test:

```sh
tar -xzf agent-gateway-first-run-v0.7.3.tar.gz
cd agent-gateway-first-run-v0.7.3
./setup.sh
./run-smoke.sh
```

A successful run ends with:

```text
Common Agent turn, native A2A ingress, VirtualKey enforcement, interaction persistence, and request metrics passed.
```

This proves:

- rejection of an Agent turn without its VirtualKey;
- a protected common Agent turn over SSE;
- public native A2A Card discovery and governed JSON-RPC ingress;
- persisted interaction lookup; and
- an incremented Prometheus request counter.

Run `./start-observability.sh` to add the evaluation-only Prometheus, Tempo,
OpenTelemetry Collector, and Grafana profile. The fixture and anonymous local
Grafana access are for evaluation, not production. See the
[first-run guide](docs/getting-started/first-run.md) for prerequisites, reset
commands, and exact boundaries.

## Why Agent Gateway

Teams can usually start one Agent. The harder operational problem is giving
many users and Agents a shared boundary without losing identity, policy, or
evidence as traffic crosses Agent, model, and tool protocols.

| Need | Gateway boundary |
| --- | --- |
| Expose existing Agents as internal services | Unified AgentRoutes, VirtualKey authentication, streaming turns, cancellation, permissions, sessions, and transcripts where the runtime supports them |
| Govern model and tool access | OpenAI-, Anthropic-, and Claude Code-compatible LLM routes plus managed MCP/HTTP API connectors and MCP publishing routes |
| Connect remote Agents | Common-turn translation and governed native A2A Protocol 1.0 JSON-RPC ingress |
| Operate one configuration surface | SQLite-backed Admin API, declarative Bundle validate/apply/export, and idempotent updates |
| Inspect what happened | Persisted interactions, per-protocol metrics, Prometheus counters, and optional OpenTelemetry traces |
| Keep the control point private | Self-hosted Caddy-based or standalone runtime with operator-owned storage and deployment authentication |

This focus is intentionally narrower than a general Agent SDK or a hosted AI
platform. Agent Gateway supplies the runtime boundary; your applications,
Agents, providers, MCP servers, and any durable business workflow engine remain
separate systems.

## Agent integration paths

| Path | Use it for | What you bring |
| --- | --- | --- |
| **ACP** | Drive Codex or OpenCode as a protected internal Agent API | A workspace and upstream authentication. The repository container build includes both adapters. |
| **HTTP/A2A** | Connect an Agent implemented in any stack | A remote A2A Protocol 1.0 Agent Card and service |
| **Builtin** | Materialize configuration-defined Agents in process | A gateway LLM route, optional managed MCP tools, and a supported eino ADK topology |

All three runtimes support **Agent Turn Protocol** (`protocol: at`), the
default AgentRoute ingress. Clients send JSON to `POST /<route-prefix>/turn`
and receive SSE events. HTTP Agents can also expose native A2A ingress.
For existing SQLite stores and configuration clients, see the
[upgrade guide](docs/guides/upgrade.md#upgrading-agent-route-protocols-and-http-apis).

Claude Code uses the gateway differently: it is a client of the dedicated `cc`
Anthropic Messages ingress profile, not an ACP Agent runtime. That profile can
route Claude Code traffic to compatible domestic or international model
providers.

## Architecture

Both server modes publish validated route generations; request matching reads an
in-memory table without loading configuration storage.

![Agent Gateway architecture overview](docs/architecture/assets/agent-gateway-overview.svg)

The gateway exposes two directions of traffic:

- **Agent Control API (Agent Turn Protocol / A2A)** — consumers launch and
  drive Agents through protected routes.
- **Resource Access API (LLM / MCP)** — applications and Agents reach models
  and tools through governed routes.

A request can enter through an AgentRoute, execute through the selected ACP,
builtin, or HTTP runtime, and call back through LLM or MCP routes. VirtualKeys,
routing, configuration, and telemetry apply at the relevant boundaries. See
the [architecture overview](docs/architecture/architecture-overview.md) for the
runtime flow and dependency boundaries. In the Go source, `pkg/agent/execution`
owns common execution contracts and shared controls; `pkg/agent/runtimebackend`
implements the ACP, builtin, and HTTP backends selected by `Agent.runtime.type`.

## Choose your starting point

| Goal | Start here | Additional requirement |
| --- | --- | --- |
| Verify a governed Agent request | [Provider-key-free first run](docs/getting-started/first-run.md) | Docker Compose only |
| Evaluate Codex or OpenCode | [Coding Agent evaluation](docs/guides/evaluate-coding-agent.md) | A workspace and upstream authentication. See the guide for adapter setup. |
| Connect a remote A2A Agent | [HTTP Agent quick start](docs/getting-started/quickstart-http-agent.md) | An A2A Protocol 1.0 service, or the local fixture |
| Route OpenAI, Anthropic, or Claude Code traffic | [LLM quick start](docs/getting-started/quickstart-llm.md) | A compatible provider and credential |
| Govern MCP tools | [MCP quick start](docs/getting-started/quickstart-mcp.md) | A Streamable HTTP, stdio, or legacy SSE MCP connector |

MCP uses the official Go SDK for protocol types and upstream connections.
Streamable HTTP and stdio can connect to `2026-07-28` upstreams, and MCP
publishing routes serve the handshake-based HTTP POST/JSON profile. [MCP architecture](docs/architecture/mcp-architecture.md)

## What ships

- **Agent runtimes:** native ACP pooling and lifecycle management, an in-process
  eino ADK host for builtin Agents, and HTTP/A2A translation and native ingress.
- **Resource gateways:** concrete and logical model exposure, MCP
  discovery and execution, credentials, VirtualKeys, and per-domain admission
  limits.
- **Operations:** SQLite persistence, Admin APIs, declarative Bundles, durable
  usage events, interaction views, Prometheus metrics, and optional OTLP export.
  ACP metrics support filtering and grouping by `launcher_id`. Follow the
  [upgrade guide](docs/guides/upgrade.md#upgrading-the-sqlite-usage-schema)
  when reusing a SQLite database with a newer binary.
- **Ingress profiles:** OpenAI-compatible, Anthropic Messages, the separate
  Claude Code-compatible `cc` profile, MCP, common Agent turns, and A2A Protocol
  1.0 JSON-RPC.
- **Distribution modes:** `agw` for the Caddy-based runtime, `agwd` for the
  standalone daemon, and `agwctl` for management and validation.

LLM routes explicitly expose ProviderModels (concrete upstream bindings) and
independent LogicalModels (shared candidate selection and fallback) under
route-visible names. Each route uses only one target kind. ProviderModel routes
expose one Provider's real model names; LogicalModel routes support aliases and
cross-provider selection and per-candidate capability overrides. Discovery supplies
capabilities for upstream bindings, and each route controls which names clients can use.
LLM route JSON uses `match_policy` and a `target_policy` of `type: models`;
unknown route fields and unsupported policy types are rejected on writes.
Chat streaming with `stream_options.include_usage: true` returns a final usage
chunk when the upstream supplies usage.
Manage LogicalModels through `/admin/llm/models/logical` or Bundle `logicalModels`.
Existing `providerModels` entries supply optional model-level policy. See the
[model routing guide](docs/guides/logical-model-routing.md) and
[complete example](examples/gateway.bundle.llm.logical-model.yaml).

LLM routes can be shared by multiple Agents and direct API clients. Builtin
model calls, including custom factory dependencies, retain the executing Agent
identity for usage. `/admin/agents/{id}/usage` includes builtin turn/resume
statistics alongside attributed LLM tokens and MCP calls; direct LLM calls
without that identity are counted only at route level. Agent entry routes and
VirtualKey authorization remain independent. Admin deletion rejects LLM and MCP routes
still referenced by an Agent. The check and deletion are serialized with Agent
writes, which validate resource route existence and kind.

Agent definitions in Admin writes, Bundles and storage reject unknown fields
and duplicate names, including case variants. Omit response-only fields such
as `runtime_status` and `capabilities` when updating an Agent.
`PUT /admin/agents/{id}/resources` replaces both `routes` and `resources`.
Include both to retain existing references. A null body, unknown fields or
duplicate names (including case variants) return HTTP 400 without changing the Agent.

Use `allowed_route_ids` to restrict a VirtualKey. The Admin API rejects
null bodies and unknown fields on creation and replacement. Both Admin
and Bundle reject repeated VirtualKey fields even when their case differs.
The same rule applies to top-level Bundle fields such as `virtualKeys`.
Deleting an LLM, MCP or Agent route removes its ID from each VirtualKey in
the same transaction. Other grants and unrestricted keys stay unchanged.
A key that loses its last grant is retained and disabled. Assign an existing
route in `allowed_route_ids` before enabling the key again.

Agent Turn Protocol requests to `/turn` and `/permission` return HTTP 413
when the JSON body exceeds 4 MiB.

Builtin sessions belong to the original Agent runtime, route and VirtualKey.
Recreating a key under the same ID does not transfer sessions or approvals.
Use separate keys to isolate callers. A keyless route shares one caller scope.
Within a builtin Connector selection, an omitted or empty `tools` list
exposes the entire catalog. Blank names are invalid.
Unknown or duplicate fields in `runtime.builtin` are rejected. Names that
differ only in case count as duplicates, including the enclosing `runtime`
and `builtin` fields. Set
`permissions.mode` to `interactive` to require approval. The default is
`auto_approve`.
For interactive tools, read `request_id` and `data.calls[].action_id` from
the latest permission event. Resume on the same `POST /<agent-route>/turn`
using `permission.request_id` and `permission.decisions[].action_id`.
Model call IDs can repeat. Admin and Agent routes reject unknown or duplicate
decision fields without consuming the approval. Admin also rejects null bodies.
After an Admin decision send only the request ID
inside `permission`. Sessions and approvals are process-local.
Topologies support four levels including the root and implicit leaves.
At runtime, `policy.max_agent_depth` also applies to the default
`general-purpose` child in a `deep` topology.
Omit a nested model to inherit it or supply `llm_route_id` with the override.
Plain `loop` topologies default to 10 rounds. Retry-enabled graphs buffer
each message until its attempt succeeds. For builtin turn and approval
timeouts, use whole seconds from 0 to 9223372036. Zero selects the default.
If `turn_timeout_seconds` expires during a model call, the SSE stream ends
with a `backend_timeout` error. Terminal errors retain the `session_id` and
any resume `request_id` from the session event. See the
[builtin runtime guide](docs/design/builtin-agent-runtime.md#9-interrupt-and-human-in-the-loop-tool-permissions).

For Chat Completions, use an `openai` provider when specifying
`tools[].function.strict` as `true` or `false`. The gateway forwards the
complete tool definitions and choice. Routes skip candidates that cannot
forward this field and reject the request if none qualify. The upstream
model enforces the schema.

Responses function namespaces retain distinct tool identities, including same-name
functions in different groups. Responses-via-Chat flattens them with reversible
aliases. Native Responses preserves namespaces by default; native endpoint
providers (`openai`, `grok`, `codex`) accept
`options.responses_tool_namespaces: "flatten"` for endpoints requiring flat tools.
See [namespace compatibility](docs/design/provider-compatibility.md#responses-tool-namespaces)
for supported conversions and explicit rejection boundaries.

Responses-via-Chat also emulates unscoped `custom` tools, including Codex
`apply_patch`, using a function with one string `input` argument. Calls, streaming
events and explicit history are restored to custom-tool format. Grammar tools are
rejected by default. Set Provider `options.responses_custom_tool_grammar: "prompt"`
to explicitly emulate Lark/regex grammars as model instructions, including Codex
`apply_patch`. This provides no grammar constrained decoding or validation; use a
native Responses upstream when those guarantees are required.

Provider implementations and protocol fidelity vary by upstream. Check the
[provider guide](docs/guides/providers.md),
[provider option reference](docs/reference/provider-option-reference.md), and
[evaluated capability matrix](docs/reference/capabilities.md) before choosing a
production path.

## Current boundaries

- The Community limiter is process-local; a production distributed limiter and
  multi-node HA coordination are not included.
- Memory, durable workflows, schedules, durable human Tasks, enterprise IAM/SSO,
  organization roles, cost budgets, and a durable compliance audit ledger are
  not implemented.
- Interactive Agent tool permission decisions are implemented, but they are not
  a general human-task workflow system.
- ACP execution requires a workspace and upstream authentication. Select the
  `codex` or `opencode` built-in launcher, or register a deployment-owned
  ACP v1 stdio adapter through `acpLaunchers` in a GatewayBundle with
  `agwctl apply`. A launcher specifies the executable, fixed startup arguments,
  and optional `cwd_flag` parameter name. Each Agent sets its default directory
  in `runtime.acp.cwd` and can append its own `runtime.acp.args`.
  `GET /admin/acp/launchers` lists the registered built-in and custom launchers
  with their settings and an `is_custom` flag.
  See [deployment launchers](docs/reference/acp-technical-spec.md#deployment-launchers).
- The ACP pool defaults to 60 seconds of idle time, 12 processes per Agent
  and 32 across the gateway, including pending starts and transient readers.
  Configure the [ACP pool](docs/reference/acp-technical-spec.md#acp-process-pool)
  in a single global `agent_gateway` block or with `agwd --acp-*` flags. Existing
  Agents that omit `idle_ttl` inherit the new expiry. Declare each ACP field
  once. Case variants count as duplicates. Pass the returned
  `session_id` to restore an expired conversation on a load-capable adapter.
- Standalone startup bundles load providers, model declarations, and LLM routes.
  Apply Agent definitions and Agent/MCP routes with `agwctl apply`.
- OAuth refresh requires the separately installed `agw-auth` command or a
  compatible external refresher.
- Operational events and traces provide telemetry; they are not a compliance
  record.

The [evaluated capability matrix](docs/reference/capabilities.md) separates
implemented, externally dependent, and roadmap behavior. Roadmap capabilities
are not presented as shipped features.

## Install and operate

Published release archives support Linux and macOS on amd64 and arm64. The
[release installation guide](docs/guides/install-release.md) covers checksums,
container images, runtime identity, persistence, and shutdown behavior.

When building the gateway image locally, set `ALPINE_MIRROR` to the Alpine APK
mirror's base URL, before the version and repository path. Omit the argument to
use the base image's default repositories.

```sh
docker build \
  --build-arg ALPINE_MIRROR=https://mirrors.tuna.tsinghua.edu.cn/alpine \
  -t agent-gateway:local .
```

To build all three binaries from source:

```sh
make build
```

The binaries have separate roles:

| Binary | Role |
| --- | --- |
| `agw` | Caddy-based gateway runtime; retains standard Caddy commands such as `run`, `reload`, `validate`, and `hash-password` |
| `agwd` | Standalone gateway daemon backed by the shared config store |
| `agwctl` | Management CLI for Bundle validation/apply/export and Admin operations |

The shared Go Bundle schema, YAML codec, and local validation live in
[`pkg/gateway/bundle`](pkg/gateway/bundle); apply/export execution lives in
`pkg/distribution/ctlcmd`.

Use numeric YAML values for supported Provider options such as `context_window`
and DeepSeek's `max_tokens` and `temperature`. Storage and Bundle export preserve
large integers and decimal precision in Provider options.

Use the [Bundle guide](docs/guides/bundle-yaml.md) for dynamic configuration,
the [Caddyfile reference](docs/reference/caddyfile-reference.md) for the Caddy
runtime, and the [runtime modes reference](docs/reference/runtime-modes.md) to
choose between `agw` and `agwd`.

LLM request bodies default to 16 MiB. For larger histories or inline attachments,
set `max_llm_request_body_bytes 67108864` inside the Caddy
`agent_route_dispatcher` block, or run `agwd --max-llm-request-body-bytes 67108864`
for a 64 MiB limit. Zero selects the default; negative values are rejected.
See [request body limits](docs/guides/routes.md#llm-request-body-size).

## Documentation

- [Documentation index](docs/README.md)
- [Getting started](docs/getting-started/README.md)
- [Task-oriented guides](docs/guides/README.md)
- [API and configuration reference](docs/reference/README.md)
- [Current architecture](docs/architecture/README.md)
- [Design decisions and contracts](docs/design/README.md)
- [Release notes](docs/releases/README.md)
- [Contributor verification](docs/development/README.md)

## Upgrading

v0.7.3 tightens configuration validation. Before replacing binaries, inspect
existing routes and Agents for legacy direct-provider targets, non-null budgets,
and ambiguous route matches using the [offline recovery tool](docs/guides/architecture-config-recovery.md).
Affected configurations require explicit repair and can otherwise prevent startup.
Use `--export-repairs ./repairs.json` to generate a validated repair batch from an
old SQLite database.
Review the [upgrade guide](docs/guides/upgrade.md) for backup, repair and rollback
steps, including the external CLI-auth cutover for older stores.

## Community and license

Use [GitHub Issues](https://github.com/agent-guide/agent-gateway/issues) for
reproducible defects, provider compatibility reports, feature proposals, and
documentation gaps. Do not include credentials, private prompts, or private
configuration. Report suspected vulnerabilities through the private process in
[SECURITY.md](SECURITY.md).

Contributions are welcome; start with [CONTRIBUTING.md](CONTRIBUTING.md).
Agent Gateway is licensed under [Apache License 2.0](LICENSE).

Authenticated common HTTP Agent sessions are bound to the VirtualKey, route and
runtime definition that created them. A session ID alone grants no continuation
access; unknown ownership after restart requires a new conversation.

ACP threads, transcripts and permission decisions are scoped to the authenticated
VirtualKey, route and runtime. Only updates for the bound session reach the
stream, metadata cache and transcript. After a restart or ownership-cache
eviction, start a new conversation.

- Continue with the top-level `session_id` from the stream. To start over on
  the same thread, set `options.runtime.fresh_session` to `true` and use the
  newly issued ID. Previous IDs retain their original bindings. An explicit
  continuation can move to another thread name with the same route, key,
  Agent configuration, workspace and model.
- Session lists preserve each owned session’s `cwd`, metadata and pagination.
  The gateway resolves symbolic links when checking `allowed_roots` and
  reuses a pool entry for equivalent workspace paths. After the idle timeout,
  a continuation or transcript read releases the expired writer before loading.
  If cleanup is already in progress, retry after HTTP 429 (`session_busy`).
  On a transient connection, initialization and the session list or
  transcript request share a 30-second deadline.
- Resolve permissions before the stream ends. Unanswered requests expire
  with the turn. Wait for completion before continuing the same thread or
  session, even when restoring on another thread. Reading a Codex transcript
  also requires an idle writer. Busy requests return HTTP 429.
- For pool recovery, copy the scoped `THREAD-ID` from `agwctl acp-runtime get`
  into `agwctl acp-runtime close-thread <agent-id> <thread-id>`.
- At capacity, starting over or restoring a session can replace an idle process
  on that thread in the same workspace and model if the adapter supports
  `session/load`. The adapter owns history persistence.
- An ACP `permission_required` stop ends the run. Pending decisions expire
  with the turn.

HTTP API tools can be configured without an upstream MCP server. See the
[HTTP API connector guide](docs/guides/http-api-connectors.md) and
[connector runtime architecture](docs/architecture/connectors.md). MCP ingress
request, cancellation and progress tracking lives in `pkg/gateway/mcproute/tracking`; shared
Connector destinations are trusted by default, including HTTP and internal
addresses. Optional host `connector_egress` mode `public_only` restricts both
HTTP API and MCP HTTP/SSE to public HTTPS 443 plus exact `allow_origin` exceptions.
Standalone uses `--connector-egress-mode public_only` and repeatable
`--connector-egress-allow-origin` flags. See the guide above for configuration
and migration from the removed HTTP-only policy file.

Connector execution contracts live in `pkg/connector/execution`. The parallel
`pkg/connector/mcp` and `pkg/connector/httpapi` packages own upstream execution;
Connector Manager owns shared admission and configuration changes. Builtin and
custom factory tools use the same generation-bound execution leases. Internal
MCP tool discovery includes every page; external MCP clients control pagination.

Connectors use an immutable `id` for references and an editable `name` for display;
changing the display name preserves Agent and route references.

Connector execution edits and deletion require removing Agent and MCP route
references and waiting for active/queued work to finish. Display-only edits
preserve sessions; disabling and credential revocation remain available.
Bundle apply updates resources individually and can partially succeed; it does
not provide cross-resource atomic publication or group recovery.
