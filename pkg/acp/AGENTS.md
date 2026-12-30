# pkg/acp — AGENTS.md

Scope: native ACP runtime configuration and protocol integration. The root
`AGENTS.md` rules apply. Architecture, endpoint inventories, and implementation
status belong in `docs/architecture/acp-architecture.md`.

## Boundaries

- ACP is implemented natively in this repository; do not add a dependency on
  `github.com/beyond5959/ngent`.
- All deployment launchers use the same stdio ACP v1 client in
  `pkg/acp/client`. Require a JSON-RPC 2.0 envelope and ACP v1 handshake
  before any session operation. Shared update parsing belongs in
  `pkg/acp/session/acpupdate`.
- `pkg/acp/launcher` owns bundled per-agent launch presets and the persisted
  launcher record format. Launchers supply a trusted executable, arguments and
  optional cwd flag. `pkg/acp/session` applies the launcher to execution config.
  Both hosts use the `acp_launchers` SQLite ConfigStore for custom definitions.
  Online Bundle apply sets one definition per ID. `codex` and `opencode` are
  reserved. Agent publication validates launcher references. Offline export maps
  legacy built-in adapter settings to the equivalent Agent fields. Custom
  executables and reserved-name overrides require explicit repair. Agent-owned
  settings supply extra arguments, the default cwd, environment and session
  options. Process startup appends the launcher-defined flag name and effective
  cwd when configured. The effective cwd is used for the subprocess and ACP
  session creation or loading regardless of whether a flag is configured.
  Supply `agent_id` separately as the runtime owner key and keep Agent
  control-plane dependencies out of `pkg/acp`.
- Pooled instances record the effective config hash and publication generation
  in `session.Config.Fingerprint`. Reverting a change must never readmit an
  earlier generation's requests or capability observations. A
  turn never reuses an instance whose fingerprint differs from the current
  config, and `Manager.RetireOwner(ownerID, keepFingerprint)` closes idle
  stale instances immediately while active ones drain their in-flight turn
  and are reaped by the janitor once idle. The manager also records the current
  accepted owner fingerprint and rechecks it before inserting a newly created
  process, so a pre-retirement request cannot repopulate the pool afterward.
  Shutdown also rejects late launcher publications and process insertions.
  Require the current fingerprint for transient readers as well as writers.
  Recheck it after closing displaced processes before opening a replacement.

## Protocol invariants

- ACP permission handling is fail-closed. Interactive replies use the nested
  ACP outcome shape and preserve the exact option ids supplied by the agent;
  never reply with a flat `approved`/`declined` outcome.
- Do not add `model` or `modelId` to `session/new` or `session/prompt`. Apply
  model selection and other overrides through `session/set_config_option` using
  agent-advertised option IDs.
- Keep permission replies off the transport read loop. Missing streaming
  clients, timeouts, and transient session-list/transcript connections must
  fail closed. Permission requests must match the active turn's session ID
  and expire when that turn ends. Fence late permission callbacks before
  releasing the turn sink to its caller.
- Bound stdio writes by the operation context and the transport's write
  timeout. Retire the connection if an active write is interrupted because
  the pipe can contain a partial JSON-RPC frame.
- Continue draining prompt updates for the configured quiet grace period after
  the prompt result; real adapters may deliver final message chunks after the
  result.
- Match the exact bound session ID before parsing prompt updates, caching
  metadata or replaying transcripts. Ignore updates without a session ID.
  Apply configuration replies and updates by inbound frame order. Deferred
  metadata delivery must never overwrite a later confirmed model choice.
- Keep raw wire session IDs and host ownership distinct. All launchers use
  the same ACP v1 session operations.
- Prompt and transcript subscribers must report buffer overflow as an error.
  The lifetime metadata cache uses a separate best-effort subscription. A
  prompt whose stream overflows must retire its process from reuse.

## Sessions and errors

- Transcript reads use a transient connection first. Only an exact
  `thread_active_writer` conflict for the requested ID permits one replay
  on the matching idle writer under exclusive scope admission. Require the
  current fingerprint, owner, workspace, session and load capability. Keep
  permission handling closed. Retire an interrupted replay connection.
- Check advertised ACP capabilities before calling session list or load.
  Cache handshake evidence for the current owner fingerprint and discard
  observations from retired configurations. Capability reads do not start
  subprocesses.
- Resolve cwd and allowed roots at runtime before opening a process. Use the
  same canonical path for pool lookup, startup and ACP session operations.
- Apply the optional session-list `cwd` filter in the gateway after
  symlink-canonicalizing both sides; never forward that filter to the agent.
- Preserve the shared HTTP error contract: missing Agent is `404`,
  client-correctable input represented by `acpsession.ErrInvalidRequest` is
  `400`, and agent/transport failure is `502`.
- Expose the exact pool thread ID to operators for CloseThread. Never
  recover a thread by matching an unscoped client name across callers.
- Cross-thread adoption requires an explicitly owned session and a matching
  trusted client scope, owner, fingerprint, cwd and model. Keep client scope
  out of wire requests, diagnostic scopes and logs.
- A busy thread and explicit continuation of its active session share the
  same busy error. Reserve the authenticated session before starting a
  restore, independent of the destination thread. Release it on all exits.
- A fresh turn uses the thread scope even if an old session ID is supplied.
  Keep explicit session bindings and usage aligned with native IDs.
  At capacity, only fresh turns and
  explicit restores may displace an idle, load-capable session in the same
  scoped thread, cwd, model and configuration generation.
- Count idle time from turn completion. Check expiry before both reuse and
  adoption even between janitor ticks. Close expired session writers before
  a continuation or transcript reader opens a new connection. A concurrent
  cleanup keeps that owner and session busy until the writer has exited,
  including when a replacement covers its slot.
- The gateway-wide cap counts pooled writers, pending starts, transient
  session and transcript readers, and deferred cleanup. Reserve under the
  pool lock, close outside it and keep replacement slots reserved until
  publication or failure. Never evict an unrelated live writer at capacity.
  Apply the 30-second deadline to the entire transient ACP exchange,
  including session/list or session/load after a successful initialize.
  Initialize warnings must use structured status only. Keep raw stderr,
  RPC text and scope identifiers out of logs and Prometheus labels.
- Count starts and writers awaiting cleanup toward the owning Agent’s
  `max_instances`. A same-owner replacement shares one slot. Reserve a slot
  before opening the process and release it on every setup outcome. Reclaim
  dead, expired and retired idle slots before rejecting a turn for capacity.
- Pool changes must preserve dead-instance eviction, idle cleanup, instance
  caps, and scope rebind: a session-addressed turn adopts the live instance
  already bound to that session rather than spawning a second process.
- Agent-bound turns register their exact common `run_id` in the native runtime.
  Force cancellation must send ACP `session/cancel` through that run's live
  instance and cancel only its context; never implement ordinary run cancel by
  closing an owner scope, thread, or pooled process. Before the live instance
  and protocol session id are bound, cancellation must return a retryable error
  and leave the run context alive; it must never silently skip the native frame.
  Agent deletion/runtime retirement is distinct from an operator exact-run
  cancel: it records a fail-closed cancellation request even in the pre-bind
  window, and native bind must send `session/cancel` before allowing the prompt
  loop to start. The common bulk-cancel path uses bounded retry for backends
  that cannot persist this pending state.
- ACP Agent permission decisions are claimed by the common Agent permission
  broker before the ACP waiter is resolved. The native waiter is continuation
  state only. Common records retain only an opaque continuation token; raw ACP
  permission params and the native request id remain in the ACP-owned store.
