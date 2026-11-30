package connector

import (
	"context"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func (m *Manager) ListTools(ctx context.Context, id string) ([]*sdk.Tool, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	if v.catalog != nil {
		return v.catalog.Tools(), nil
	}
	return m.mcpEngine.ListTools(ctx, v.mcpTarget)
}
func (m *Manager) ListToolsPage(ctx context.Context, id, cursor string) (*sdk.ListToolsResult, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	if v.catalog != nil {
		if cursor != "" {
			return nil, fmt.Errorf("HTTP tools do not paginate")
		}
		return &sdk.ListToolsResult{Tools: v.catalog.Tools()}, nil
	}
	return m.mcpEngine.ListToolsPage(ctx, v.mcpTarget, cursor)
}

func (m *Manager) ListResources(ctx context.Context, id string) ([]*sdk.Resource, error) {
	result, err := m.ListResourcesPage(ctx, id, "")
	if err != nil {
		return nil, err
	}
	return result.Resources, nil
}
func (m *Manager) ListResourcesPage(ctx context.Context, id, cursor string) (*sdk.ListResourcesResult, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	return m.mcpEngine.ListResourcesPage(ctx, v.mcpTarget, cursor)
}

func (m *Manager) ListResourceTemplates(ctx context.Context, id string) ([]*sdk.ResourceTemplate, error) {
	result, err := m.ListResourceTemplatesPage(ctx, id, "")
	if err != nil {
		return nil, err
	}
	return result.ResourceTemplates, nil
}
func (m *Manager) ListResourceTemplatesPage(ctx context.Context, id, cursor string) (*sdk.ListResourceTemplatesResult, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	return m.mcpEngine.ListResourceTemplatesPage(ctx, v.mcpTarget, cursor)
}

func (m *Manager) ListPrompts(ctx context.Context, id string) ([]*sdk.Prompt, error) {
	result, err := m.ListPromptsPage(ctx, id, "")
	if err != nil {
		return nil, err
	}
	return result.Prompts, nil
}
func (m *Manager) ListPromptsPage(ctx context.Context, id, cursor string) (*sdk.ListPromptsResult, error) {
	v, ctx, done, err := m.admit(ctx, id, "")
	if err != nil {
		return nil, err
	}
	defer done()
	return m.mcpEngine.ListPromptsPage(ctx, v.mcpTarget, cursor)
}
