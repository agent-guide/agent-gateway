# Configure concrete and logical models

A concrete route can expose a model by Provider ID and upstream model name.
Use a LogicalModel for a stable alias, candidate selection, capability
overrides or fallback. Both use the `models` route policy.

1. Create Providers with their connection settings.
2. Use `GET /admin/llm/models/providers/{provider_id}/discovered` to check
   model names and capabilities. To refresh immediately, use
   `POST /admin/llm/models/providers/{provider_id}/refresh`.
3. Create a route with explicit model bindings or references to LogicalModels.
4. Grant the route to a VirtualKey.

The complete [model Bundle example](../../examples/gateway.bundle.llm.logical-model.yaml)
includes Providers, a shared LogicalModel, a logical route and a VirtualKey.
Validate and apply it with the following commands.

```sh
agwctl validate -f examples/gateway.bundle.llm.logical-model.yaml
agwctl apply -f examples/gateway.bundle.llm.logical-model.yaml
```

The route target policy is:

```yaml
type: models
default_model: chat
model_targets:
  - name: chat
    kind: logical-model
    logical_model_id: chat-default
```

Clients submit `model: chat`. An omitted model uses `chat`.
Other names are rejected even if they exist in the model catalog.

For a concrete route, use this policy instead:

```yaml
type: models
default_model: gpt-4.1
model_targets:
  - kind: provider-model
    provider_id: openai-main
    upstream_model: gpt-4.1
```

ProviderModel routes allow several models from one Provider. The client uses the
real upstream model name; `name` is derived from `upstream_model` when omitted,
and a differing name is rejected. These routes have no candidate fallback.
A route cannot mix ProviderModel and LogicalModel targets or directly expose
multiple Providers. Use a LogicalModel for cross-provider selection or aliases.

Configure `strategy`, candidate weights and priorities, and `fallback` on the
LogicalModel. Set `capability_overrides` on a candidate when the discovered
capabilities need adjustment. An explicit `false` disables a capability and
omitted fields inherit the binding capabilities.

Reuse the same LogicalModel from additional `openai`, `anthropic` or `cc` routes.
An update to the LogicalModel affects every reference without rewriting routes;
the protocol adapter still filters candidates against the request's requirements.

Management endpoints:

| Resource | Collection | Item identity |
|---|---|---|
| ProviderModel | `/admin/llm/models/provider` | `/{provider_id}/{upstream_model}` |
| LogicalModel | `/admin/llm/models/logical` | `/{id}` |

Collections support GET/POST; items support GET/PUT/DELETE. A PUT body identity
must agree with the path when present. Release references before deletion,
including references in disabled routes or LogicalModels.

Use `agwctl model provider list|get|delete` and
`agwctl model logical list|get|delete` to inspect or remove models. Create and
update them through Admin or Bundle apply; `agwctl export` includes both families.

Optional ProviderModel policies provide model-level enablement, capabilities
and custom credential scopes. The gateway warms discovery for active bindings
that need a capability baseline from the Provider. Features such as streaming, tools and vision use the cached
capabilities or explicit configuration. Plain requests can use the route
binding while discovery is pending. Discovery uses the Provider's own
connection settings. When the model list is unavailable, set the capabilities
your clients need in a ProviderModel policy or on the LogicalModel candidate.

In Caddyfile, use `target model <provider-id> <upstream-model>`. Static Bundles
accept the same bindings and optional policies. Logical resources use
`logical_model <id>` with candidates, and routes use
`target logical <name> <logical-model-id>`. Static models are read-only via Admin.
