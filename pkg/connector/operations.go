package connector

import (
	"context"

	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
	connectormcp "github.com/agent-guide/agent-gateway/pkg/connector/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func (m *Manager) CallTool(ctx context.Context, id, name string, args map[string]any, progressCh chan<- connectormcp.UpstreamProgress) (*sdk.CallToolResult, error) {
	lease, err := m.Acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	call := execution.ToolCall{Name: name, Arguments: args}
	if progressCh != nil {
		call.Progress = func(p execution.Progress) {
			select {
			case progressCh <- connectormcp.UpstreamProgress{ProgressToken: p.ProgressToken, Progress: p.Progress, Total: p.Total, Message: p.Message}:
			default:
			}
		}
	}
	out, err := lease.CallTool(ctx, call)
	return out.Result, err
}

func (m *Manager) ReadResource(ctx context.Context, id, uri string, progress chan<- connectormcp.UpstreamProgress) (*sdk.ReadResourceResult, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	return m.mcpEngine.ReadResource(ctx, v.mcpTarget, uri, progress)
}
func (m *Manager) GetPrompt(ctx context.Context, id, name string, args map[string]any, progress chan<- connectormcp.UpstreamProgress) (*sdk.GetPromptResult, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	return m.mcpEngine.GetPrompt(ctx, v.mcpTarget, name, args, progress)
}
func (m *Manager) Complete(ctx context.Context, id string, ref sdk.CompleteReference, argument sdk.CompleteParamsArgument, args map[string]string) (*sdk.CompleteResult, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	return m.mcpEngine.Complete(ctx, v.mcpTarget, ref, argument, args)
}
