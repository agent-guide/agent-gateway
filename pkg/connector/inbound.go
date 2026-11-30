package connector

import (
	"context"

	connectormcp "github.com/agent-guide/agent-gateway/pkg/connector/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func (m *Manager) Initialize(ctx context.Context, id string) (*sdk.InitializeResult, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	if v.catalog != nil {
		return &sdk.InitializeResult{
			ProtocolVersion: connectormcp.ProtocolVersion,
			Capabilities:    &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}},
			ServerInfo:      &sdk.Implementation{Name: "agent-gateway", Version: "dev"},
		}, nil
	}
	return m.mcpEngine.Initialize(ctx, v.mcpTarget)
}
