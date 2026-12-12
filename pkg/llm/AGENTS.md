# pkg/llm — AGENTS.md

Scope: the LLM provider layer (`pkg/llm/provider/` plus the built-in provider
runtimes). Paths are repository-root relative;
the root `AGENTS.md` global rules apply.

## `provider/`

This package defines the provider interface and provider registry.

Important files:

- `provider.go`: provider request and response types
- `registry.go`: provider factory registration

ProviderOptions decodes numbers as `json.Number` across storage, Admin
and Bundle to keep exact values through export and reapply. Preserve integral
decimal and exponent forms for integer settings.

Provider config `api_key` values are provider-local fallback configuration.
They do not register as managed credentials and do not participate in credential scheduling.

HTTP model discovery connects directly to the configured endpoint. It rejects
redirects, limits each response page to 4 MiB, and reports upstream HTTP statuses
without exposing response bodies or redirect URLs in diagnostics.

Built-in provider runtime packages:

- `openai`
- `anthropic`: delegates chat/streaming to the eino-ext `claude` component (official anthropic-sdk-go); the provider keeps thinking-budget normalization, request metadata, signed-thinking replay adaptation, and ListModels. The adapter captures the raw non-streaming response to restore every signed/redacted thinking block that eino flattens or discards. The pinned eino streaming parser still discards upstream `redacted_thinking`, so streaming can replay redacted blocks already present in client history but cannot capture new ones. `anthropicbase` remains the hand-rolled Messages wire layer used by `claudecode` and the exact signed/redacted replay patch used by the eino adapter; `claudecode` captures and replays both block types directly from both wire modes. The official v0.1.25 component has a known race in `ChatModel.Stream` when it concatenates buffered empty messages; the repository temporarily accepts that upstream issue and excludes only this provider package from the CI race run. Upgrading `eino-ext/components/model/claude` requires running all tests under `pkg/llm/provider/anthropic`; those tests pin the component's private Extra keys and streaming block-boundary behavior.
- `claudecode`: Anthropic Messages wire provider with Claude Code fingerprint,
  signed/redacted thinking-block replay, native Anthropic server-tool request,
  response, citation, and history replay, and generic capability/default-token
  overrides for compatible endpoints. Provider-type capability metadata filters
  native Anthropic tools and opaque content history before credential selection;
  the eino-backed `anthropic` provider does not currently preserve web-search
  response blocks and is therefore ineligible for that state.
- `codex`
- `gemini`: model discovery sends its API key in `x-goog-api-key`, uses the
  configured endpoint directly, and reports upstream HTTP error status.
  Discovery maps the supported generation methods to streaming capability and
  preserves model token limits.
- `ollama`
- `openrouter`
- `deepseek`: delegates chat/streaming to the eino-ext `deepseek` component
  (`deepseek-go` underneath); the provider retains request compatibility,
  thinking-mode defaults, and Responses-via-chat adaptation
- `zhipu`
- `qwen`: DashScope OpenAI-compatible mode via the eino-ext `qwen` component; optional `enable_thinking` provider option, per-request reasoning fields override it
- `grok`: xAI OpenAI-compatible Chat Completions via the eino-ext `openai` component (no dedicated grok/xai eino-ext module); native `/v1/responses` for stateful and server-tool requests; optional `reasoning_effort` (`none|low|medium|high|xhigh`) with `none` forwarded only on grok-4.3; strips `stop` / `presence_penalty` / `frequency_penalty` when the selected model is reasoning. Server-side search uses Responses tools (`web_search`, `x_search`) on `POST /v1/responses`, not a provider `search_mode`; unknown tool object fields are preserved on round-trip.

eino bridge (a standalone library, one of the PB0 prerequisites of the
builtin agent runtime — see `docs/design/builtin-agent-runtime.md` §11):

- `pkg/llm/provider/einomodel` adapts the narrow `ChatProvider` interface
  to `model.ToolCallingChatModel`. Preserve bound and per-call tools. The
  Gateway supplies a live route adapter to keep scheduling, fallback and
  usage attribution current for every builtin call.

The sibling bridge `pkg/connector/einotool` presents gateway-managed MCP tools as
eino `InvokableTool`s — see `pkg/connector/AGENTS.md`.

Self-implemented chat providers (`codex`, `claudecode`) fire the eino
callback aspect functions through the `provider.OnChatStart/OnChatEnd/
OnChatError/OnChatStreamEnd` helpers (`callbackaspects.go`), so registered
callbacks handlers observe every chat provider uniformly.

Provider registration rules:

Compatibility dimensions remain separate: ingress `cc`, upstream provider type,
`options.compact` shaping and ACP `runtime.acp.launcher` have different owners. Keep
`docs/design/provider-compatibility.md` aligned with constructors and actual
request construction. Base embedding alone does not prove that a provider uses
CCCompat, and parser availability does not prove strict constructor validation.
No `compact` rename or stricter inapplicable-mode rejection is introduced by
the architecture inventory.

- implement the `provider.Provider` interface
- register the factory with `provider.RegisterProviderFactory(...)`
- register stable protocol-fidelity metadata with an explicit single dialect
  and its atomic feature set through
  `provider.RegisterProviderTypeCapabilities(...)` when route candidate
  filtering must happen before provider construction or credential selection
- add a blank import for the runtime provider package in `cmd/agw/main.go`, `cmd/agwd/main.go`, and `cmd/agwctl/main.go`; agwctl needs it because `validate`/`apply` check `provider_type` against the locally linked provider registry

## Native protocol state

Protocol-native values that the generic eino message model cannot express use
the scoped, dialect-neutral `provider.ProtocolState`. Request tools and tool
choice live on `ChatRequest.ProtocolState`; history blocks, ephemeral response
bodies, and stream events use the one neutral message Extra carrier. The
registered dialect codec owns raw capture, presence-aware baseline digests,
differential overlay, stream folding, and duplicate-fragment validation.
`einomodel` carries request state through one impl-specific option and folds
response/stream transport state into persistent history before returning it.

OpenAI Chat Completions attaches `openai.chat.strict_tools` for explicit
`function.strict` booleans. The `openai` provider replays all request-scoped
tool declarations and the choice together, preserving the original schemas.
Keep ordinary tools portable and Responses-via-Chat validation independent.

The Messages AST derives one immutable `ProtocolRequirementSet`, including
bounded reasons, before generic conversion. Route selection performs only set
inclusion against the provider type's registered atomic feature set. Server-tool
request, native response, native history replay, and reasoning replay are
separate requirement-class features; body and stream relay are mode-selection
features and cannot enter request filtering. Static provider-type registration
is the single source of truth; do not add matching dialect sets or runtime
marker interfaces.

Rules for this state:

- populate request-scoped native envelopes only when at least one declaration
  is a server tool or carries non-null fields that the generic tool model cannot
  express; when raw replay is required, retain the entire ordered tool array and
  tool choice
- attach native content only when the generic model would lose information
  (unknown block type or unmodeled fields). Attaching it for ordinary text or
  `tool_use` answers pins every later turn of that conversation to a
  native-capable provider and disables incompatible candidate fallback; the
  routed provider logs the active protocol feature requirements at Debug level
- authentic Anthropic thinking signatures and encrypted/redacted reasoning
  require the Anthropic reasoning-replay feature even when `ReasoningParts`
  can represent them structurally; representation does not make opaque upstream
  state portable across providers or models
- never drop a block or tool declaration that fails to decode; replay the raw
  bytes (`anthropicbase.OpaqueContentBlock`, `anthropicbase.OpaqueToolDef`)
- the eino-backed `anthropic` provider captures successful non-stream response
  bodies for validated body relay and restores signed/redacted reasoning, but
  does not declare native stream relay or native-history replay

The routing capability model is dialect-neutral: add future Codex/OpenAI
Responses fidelity requirements as registered atomic features rather than
parallel `RequireOpenAINative` fields. Dialect-specific JSON inspection stays
inside its registered codec; neutral routing and eino packages only carry
envelopes and feature IDs.

Signed reasoning is opaque upstream state, not a portable gateway token. Routes
that replay it across tool turns must keep the same upstream provider and model;
candidate switching requires a route/session-level affinity design before the
signature can be forwarded safely.

## Responses tool namespaces

`responses_namespace.go` owns immutable execution-local mappings between
(namespace, function name) and deterministic bounded aliases. Unscoped functions
remain distinct from scoped functions. Never discard a duplicate local name
across groups; reject duplicate full identities and ambiguous choices.
Responses-via-Chat automatically lowers function namespaces. Native Responses
(`openai`, `grok`, `codex`) preserves them by default and strictly validates
`options.responses_tool_namespaces` (`native|flatten`) for endpoint-specific
lowering. Do not infer support from a vendor hostname or retry a failed request
in another format.

Lower definitions, forced/allowed choices and explicit historical calls together;
restore function identities in normal output, SSE items and final response,
including echoed tool definitions and choices. A post-generation restoration
error must stop both provider retries and routed credential/model fallback.
Patch RawJSON structurally while retaining unknown fields; typed-only updates
must not leave raw aliases on the wire. Preserve IDs, arguments and tool outputs.
History-only identities never become callable. Keep names stable across tool
reordering/removal, retries and candidates; never mutate caller requests or
store maps on shared providers. Buffer only incomplete streamed identities with
bounded pending data, reject unknown/incomplete aliases, and release on close.

Only ordinary function namespaces are lowered. Reject namespaced custom, nested, deferred
or hosted/search semantics, invalid namespaces and `previous_response_id` on
this path. The Chat bridge also rejects strict or unknown function semantics
that its shared tool model cannot represent; native lowering preserves strict
and unknown ordinary function fields. Allowed-tool sets are lowered for native
Responses but rejected by Chat if not representable. Ordinary portable function
namespaces do not add native-only route requirements. Preserve native advanced
tools on the default native path.

The Chat-only `responses_custom.go` adapter separately emulates unscoped custom
tools with one string input function before namespace lowering. Restore custom
choices, explicit history, ordinary output and custom SSE input delta/done events;
never expose JSON wrapper arguments. Reject grammar tools by default. Validate
Provider `options.responses_custom_tool_grammar` as exactly `reject` (default) or
`prompt` before Chat upstream execution. Only explicit prompt mode preserves
grammars as instructions, without grammar constrained decoding/validation.
Never let request payloads opt themselves in. Native Responses bypasses this
Chat-only option.
Bound streamed custom arguments to 1 MiB. Reject unknown/deferred/namespaced
semantics and previous_response_id. Restoration errors stop fallback.

## Scoped execution helper

`provider/einochat` shares Generate/non-stream retries/error conversion/response
wrapping for OpenAI, Qwen, DeepSeek, Grok, OpenRouter, Ollama and Zhipu. The first
six also share one-shot stream opening. Keep vendor builders explicit (model,
messages, options), OpenAI finish checks and Zhipu stream diagnostics local.
Never retry streams, consume them in the helper, add vendor switches, or route
native Responses through compatibility Chat. Anthropic/Claude Code/Codex/Gemini
remain outside this helper. See docs/design/provider-chat-execution.md.

Memory remains Proposed. Provider `EmbeddingProvider` is an independent optional
provider interface. Only implemented HTTP operations belong in the OpenAI ingress
matcher.
