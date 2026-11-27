# Unreleased

- The default AgentRoute ingress is now named **Agent Turn Protocol**, with
  `at` as its configuration value. Existing `protocol: agent` inputs and
  stored routes are read as `at`. New writes, Admin responses, bundle exports,
  and new usage events emit `at`. Clients continue to use the same HTTP
  endpoints, JSON requests, and SSE events.

- The Community container image includes Codex and OpenCode ACP runtimes.
  Mount a writable workspace and configure upstream authentication for each
  Agent. Standalone binary deployments install their ACP executables separately.
