# Unreleased

- LLM routes and LogicalModel candidates can reference upstream models directly.
  The gateway discovers capabilities off the request path for active bindings
  without an explicit capability baseline. LogicalModel candidates can
  override individual capabilities. Existing model policies continue to apply.

- The default AgentRoute ingress is now named **Agent Turn Protocol**, with
  `at` as its configuration value. SQLite store registration migrates stored
  AgentRoutes from `protocol: agent` to `at`. Use `at` in Admin writes and Bundles.
  Admin responses, bundle exports, and new usage events emit `at`.

- Removed the Memory placeholders, the unwired OpenAI embeddings paths, and
  the dedicated ACP and MCP tool summary URLs. Use the corresponding metrics
  `breakdown` endpoints. See the [upgrade guide](../guides/upgrade.md#upgrading-agent-route-protocols-and-http-apis).

- The Community container image includes Codex and OpenCode ACP runtimes.
  Mount a writable workspace and configure upstream authentication for each
  Agent. Standalone binary deployments install their ACP executables separately.

- ACP Agents share one ACP v1 stdio client. Use `runtime.acp.launcher` and
  the built-in `codex` or `opencode` configuration, or register a third-party
  launcher through `acpLaunchers` in GatewayBundle. Apply sets custom launchers
  by ID before Agents. Export includes custom launchers. Agents sharing a
  launcher can append different startup arguments via `runtime.acp.args`.
  The built-in names `codex` and `opencode` are reserved. The offline exporter
  converts legacy Agents that use built-in adapters. Legacy custom executables
  and reserved-name overrides require [explicit repairs](../guides/architecture-config-recovery.md#repair-acp-launcher-references).
  Explicit model selection uses the model option advertised by the Agent.

- ACP session reads cancel permission requests. Prompt and transcript buffer
  overflow surfaces an explicit error. Optional session capabilities reflect
  the current Agent configuration's ACP handshake, with discovery marked
  pending before the first observation.

- Go integrations use `pkg/acp/launcher` for launch presets,
  `pkg/acp/client` for ACP client requests, and `pkg/acp/session` for the
  ACP session manager and config. ACP Admin metrics use `launcher_id` for
  filters, grouping, and event fields. Historical events retain their launcher
  IDs.

- The offline SQLite recovery tool can export a validated repair batch
  with `--export-repairs`. Review the generated operations before applying
  them in a stopped-service repair with an unused `--backup` path. The
  `--service-stopped` flag has been removed.

- The SQLite usage schema stores ACP launcher IDs in `launcher_id`.
  Both hosts attempt to remove empty legacy ACP service and MCP tool policy
  columns on startup. Usage collection stays active if a SQLite dependency
  blocks cleanup. The offline recovery tool can archive historical ACP service
  IDs and backfill verified Agent IDs. Global and per-Agent interaction listings
  now honor the `permission_request_id` filter. See the [upgrade guide](../guides/upgrade.md#upgrading-the-sqlite-usage-schema).

- MCP upstream Streamable HTTP, stdio, and legacy SSE use the official Go SDK.
  Go integrations must adopt `github.com/modelcontextprotocol/go-sdk/mcp`
  protocol types in place of `pkg/mcp` types. Ingress tracking moved to
  `pkg/gateway/mcproute/tracking`. Successful tool results may omit `isError`.

- The official A2A SDK is now v2.9.0. HTTP Agent turns reject unrecognized
  upstream stream events. Native A2A ingress continues to relay validated
  JSON-RPC envelopes to the caller.

- Standalone startup Bundles reject `agents`, `agentRoutes`, and `mcpRoutes`.
  Apply those resources to a running gateway with `agwctl apply`.
