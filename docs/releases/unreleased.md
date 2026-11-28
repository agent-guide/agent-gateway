# Unreleased

- The default AgentRoute ingress is now named **Agent Turn Protocol**, with
  `at` as its configuration value. Existing `protocol: agent` inputs and
  stored routes are read as `at`. New writes, Admin responses, bundle exports,
  and new usage events emit `at`. Clients continue to use the same HTTP
  endpoints, JSON requests, and SSE events.

- The Community container image includes Codex and OpenCode ACP runtimes.
  Mount a writable workspace and configure upstream authentication for each
  Agent. Standalone binary deployments install their ACP executables separately.

- ACP Agents share one ACP v1 stdio client. Use `runtime.acp.launcher` and
  the built-in `codex` or `opencode` configuration, or register a third-party
  launcher in SQLite through the offline tool. Both gateway hosts load the
  registry from ConfigStore. Update source bundles to use the new Agent fields
  and use [offline repair](../guides/architecture-config-recovery.md#repair-acp-launcher-references)
  for stored legacy definitions. Export converts legacy built-in adapter settings.
  Explicit model selection now uses the model option advertised by the Agent.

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
