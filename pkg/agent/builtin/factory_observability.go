package builtin

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/cloudwego/eino/components/model"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/agent"
	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
)

// Factories receive the same per-call observation as declarative nodes. Wrap
// dependencies rather than the resulting graph, whose internal calls are opaque.
func (h *Host) factoryDeps(agentID string, permissions *agent.BuiltinPermissions) FactoryDeps {
	deps := FactoryDeps{}
	if h.models != nil {
		deps.Models = factoryModels{h.models, h.observer, agentID}
	}
	if h.tools != nil {
		deps.Tools = h.toolResolver(agentID, permissions, 0)
	}
	return deps
}

type factoryModels struct {
	inner    ChatModelResolver
	observer usage.InteractionObserver
	agentID  string
}

func (r factoryModels) ResolveChatModel(ctx context.Context, routeID, name string, requireTools bool) (model.ToolCallingChatModel, error) {
	m, err := r.inner.ResolveChatModel(ctx, routeID, name, requireTools)
	if err != nil {
		return nil, err
	}
	return newObservedModel(m, r.observer, routeID, r.agentID), nil
}

func (h *Host) toolResolver(agentID string, permissions *agent.BuiltinPermissions, depth int) execution.Resolver {
	return governedTools{Resolver: h.tools, observer: h.observer, agentID: agentID, permissions: permissions, depth: depth}
}

type governedTools struct {
	permissions *agent.BuiltinPermissions
	depth       int
	execution.Resolver
	observer usage.InteractionObserver
	agentID  string
}

func (t governedTools) Acquire(ctx context.Context, id string) (execution.Lease, error) {
	lease, err := t.Resolver.Acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	return governedLease{Lease: lease, policy: t}, nil
}

type governedLease struct {
	execution.Lease
	policy governedTools
}

func (t governedLease) CallTool(ctx context.Context, call execution.ToolCall) (execution.CallOutcome, error) {
	descriptor := t.Descriptor()
	ctx, err := nodeContext(ctx, t.policy.depth)
	if err != nil {
		return execution.CallOutcome{}, err
	}
	perms := t.policy.permissions
	if perms.Interactive() && !slices.Contains(perms.AutoApproveTools, descriptor.ConnectorID+"/"+call.Name) {
		args, err := json.Marshal(call.Arguments)
		if err != nil {
			return execution.CallOutcome{}, err
		}
		allowed, err := checkPermission(ctx, descriptor.ConnectorID, call.Name, string(args))
		if err != nil {
			return execution.CallOutcome{}, err
		}
		if !allowed {
			return execution.CallOutcome{Result: &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: deniedToolResult(call.Name)}}}}, nil
		}
	}
	if t.policy.observer == nil {
		return t.Lease.CallTool(ctx, call)
	}
	span, cctx := t.policy.observer.Begin(ctx, childDims(ctx, "mcp", "", t.policy.agentID))
	span.SetExtension(usage.MCPExtension{ServiceID: descriptor.ConnectorID, ConnectorType: descriptor.Type, Method: "tools/call", ToolName: call.Name})
	outcome, err := t.Lease.CallTool(cctx, call)
	span.SetExtension(usage.MCPExtension{HTTPExecution: outcome.HTTP})
	failed := err != nil || (outcome.Result != nil && outcome.Result.IsError) || outcome.Failure != nil
	if failed {
		category := "tool_call_failed"
		if outcome.Failure != nil {
			category = outcome.Failure.Category
		}
		span.AddAnnotation("error_type", category)
		span.SetExtension(usage.MCPExtension{ResultStatus: "error"})
		span.Finish(usage.InteractionOutcome{Success: false, StatusCode: 502})
	} else {
		span.SetExtension(usage.MCPExtension{ResultStatus: "success"})
		span.Finish(usage.InteractionOutcome{Success: true, StatusCode: 200})
	}
	return outcome, err
}
