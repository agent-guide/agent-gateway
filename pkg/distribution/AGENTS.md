# Distribution entry packages

The root rules apply. These packages own reusable command construction and
execution, while `cmd/agw`, `cmd/agwd`, and `cmd/agwctl` own edition-specific
imports. Read `pkg/gateway/AGENTS.md` before changing command behavior involving
routes, Bundle workflows or server adapters.

The designated reusable surfaces are:

- `distribution.Edition`, `Assembly` and `Assembly.Clone`, `Assembly.Registry`, `Assembly.Manifest`, `Assembly.AttributionPolicy`, `MetricsConfig`, `OTLPConfig`;
- `caddycmd.Command`, `New`, `Command.Assembly`, `Command.Manifest`, `Command.Run`;
- `daemoncmd.Options`, `ServerOptions`, `NewCommand`, `Run`;
- `ctlcmd.Options`, `NewCommand`, `Run`.

Their release protection follows `docs/design/enterprise-extension-contract.md`.
Candidate consumer evidence does not declare the repository or an unpublished
tag Enterprise-ready. Community metadata helpers and command annotations are
assembly implementation details. `Assembly.Factories` binds declared module IDs
to separately held callbacks; registries reject undeclared or nil factory entries.
Read `pkg/extension/AGENTS.md` before changing registration or config behavior.
Manifest queries never invoke factories or reconstruct a serving registry.

Community runtime/validation manifests must use the release version selected
in `assembly.go`, including the full `-preview.N` suffix for previews. Keep its
version test and release packaging/smoke defaults aligned when preparing a tag.

Constructors create independent flags and own copies of mutable options. Do not
load dotenv, install signals, or call `os.Exit` during import or construction.
Daemon/CLI `Run` return process exit codes; Caddy's process adapter delegates to
upstream `Main` including its exit behavior. Keep output on each Cobra tree's
writers and avoid package-global flags, output state or command pointers.

`daemoncmd.ServerOptions.MaxLLMRequestBodyBytes` and the corresponding
`--max-llm-request-body-bytes` flag feed the shared dispatcher option. Zero
selects the 16 MiB default; negative values fail before server/storage startup.
Keep this host-owned request-byte limit aligned with the Caddy dispatcher setting.

`daemoncmd.ServerOptions.ACP` supplies `--acp-default-idle-ttl`,
`--acp-default-max-instances` and `--acp-max-total-instances`. Keep their
defaults and validation aligned with the Caddy app's `acp` block. Invalid
settings fail before opening storage.

Both hosts read the `acp_launchers` ConfigStore at startup. Online Bundle
apply sets `acpLaunchers` by ID before Agents, and export includes custom
launchers. Apply checks ACP Agent launcher references against the built-ins,
the Bundle, and the target gateway before any writes.
Static startup config rejects `acpLaunchers`. Use explicit
offline SQLite operations to repair custom definitions and references.

Public signatures and their required transitive types must not expose Community
`internal/` types. Public metrics values translate through `serverassembly.UsageConfig`.
Run `make test-extension-consumer` when changing this boundary; root `go test
./...` alone cannot discover the separately rooted consumer module.

All LLM targets export `type: models` with explicit concrete/logical model
references. Reject Provider-only targets; offline conversion requires an explicit
allowlist. Both hosts inject optional static model policies and LogicalModels into the same catalog.

`AttributeKeys`, `AttributionProducer` and `EventSinks` are explicit code-owned
runtime inputs, excluded from manifests. Clone owns mutable slices; callbacks
remain distribution-owned. Sink factories create fresh instances for each server
lifecycle, never share closed sinks across Caddy reloads. Sink owners must be
linked and unique, and transport options must pass assembly validation.

`contracttest` is reusable test infrastructure, not another production SPI.
Its Distribution suite runs independently built entries in both server modes,
CLI apply/export, shared Admin protection, selected-backend admission, all three
LLM ingress profiles, SSE cancellation and persisted usage. Keep its provider
stub on loopback and its event checks content-free. External distributions own
fixture configuration, probe routes, sinks and backends.

Skip Provider and Agent writes when normalized JSON matches. Compare
numeric Provider options without rounding either side through float64. An empty optional tools
list must survive Bundle reapplication without retiring pending approvals.

Show the exact scoped `THREAD-ID` accepted by `acp-runtime close-thread`.
Preserve Admin `agent_id` on every ACP runtime diagnostic in both table and JSON output.

Apply VirtualKeys after all route families. Preserve `route_grant_required`
on disabled keys through export, comparison and apply.

Model Bundle apply order is Providers, optional ProviderModel policies, LogicalModels, LLM Routes.
Export includes `providerModels` and `logicalModels`. CLI inventory commands live
under `model provider` and `model logical`; create/update uses Bundle apply.

`daemoncmd.ServerOptions.ConnectorEgress` carries the shared public
`egress.Policy` configuration. Clone its origin slice per command. Flags
`--connector-egress-mode` and repeatable `--connector-egress-allow-origin` feed
server preparation; invalid policy fails before storage opens. The removed
HTTP-only policy-file option has no legacy flag alias.
