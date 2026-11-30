package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func (m *Engine) Initialize(ctx context.Context, target *Target) (*sdk.InitializeResult, error) {
	session, _, err := m.sessionClient(ctx, target)
	if err != nil {
		return nil, err
	}
	return cloneResult(session.client.InitializeResult())
}
