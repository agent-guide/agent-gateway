package mcp

import (
	"context"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxToolCatalogPages = 100
	maxToolCatalogTools = 10000
)

// ListTools builds a complete internal catalog. Ingress uses ListToolsPage to
// preserve the client's pagination cursor and single-page response contract.
func (m *Engine) ListTools(ctx context.Context, target *Target) ([]*sdk.Tool, error) {
	result, err := callUpstream(ctx, m, target, retryRead, func(s *Session) (*sdk.ListToolsResult, error) {
		return listToolCatalog(ctx, s.client)
	})
	if err != nil {
		return nil, err
	}
	return result.Tools, nil
}

type catalogPaginationError struct{ error }

// Keep cursors on the session that issued them. If it is replaced, the
// read-only retry starts the entire walk again.
func listToolCatalog(ctx context.Context, client upstreamClient) (*sdk.ListToolsResult, error) {
	catalog := &sdk.ListToolsResult{}
	cursor := ""
	seen := map[string]bool{"": true}
	for page := 0; page < maxToolCatalogPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result, err := client.ListTools(ctx, &sdk.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(result.Tools) > maxToolCatalogTools-len(catalog.Tools) {
			return nil, catalogPaginationError{fmt.Errorf("MCP tool catalog exceeds %d tools", maxToolCatalogTools)}
		}
		catalog.Tools = append(catalog.Tools, result.Tools...)
		if result.NextCursor == "" {
			return catalog, nil
		}
		if seen[result.NextCursor] {
			return nil, catalogPaginationError{fmt.Errorf("MCP tool catalog repeated pagination cursor")}
		}
		cursor = result.NextCursor
		seen[cursor] = true
	}
	return nil, catalogPaginationError{fmt.Errorf("MCP tool catalog exceeds %d pages", maxToolCatalogPages)}
}

func (m *Engine) ListToolsPage(ctx context.Context, target *Target, cursor string) (*sdk.ListToolsResult, error) {
	return callUpstream(ctx, m, target, pageRetry(cursor), func(s *Session) (*sdk.ListToolsResult, error) {
		return s.client.ListTools(ctx, &sdk.ListToolsParams{Cursor: cursor})
	})
}

// An upstream cursor can be scoped to its session. If a continuation fails,
// return the error so the caller can restart pagination from the first page.
func pageRetry(cursor string) sessionRetry {
	if cursor != "" {
		return noRetry
	}
	return retryRead
}

func (m *Engine) ListResources(ctx context.Context, target *Target) ([]*sdk.Resource, error) {
	result, err := m.ListResourcesPage(ctx, target, "")
	if err != nil {
		return nil, err
	}
	return result.Resources, nil
}

func (m *Engine) ListResourcesPage(ctx context.Context, target *Target, cursor string) (*sdk.ListResourcesResult, error) {
	return callUpstream(ctx, m, target, pageRetry(cursor), func(s *Session) (*sdk.ListResourcesResult, error) {
		return s.client.ListResources(ctx, &sdk.ListResourcesParams{Cursor: cursor})
	})
}

func (m *Engine) ListResourceTemplates(ctx context.Context, target *Target) ([]*sdk.ResourceTemplate, error) {
	result, err := m.ListResourceTemplatesPage(ctx, target, "")
	if err != nil {
		return nil, err
	}
	return result.ResourceTemplates, nil
}

func (m *Engine) ListResourceTemplatesPage(ctx context.Context, target *Target, cursor string) (*sdk.ListResourceTemplatesResult, error) {
	return callUpstream(ctx, m, target, pageRetry(cursor), func(s *Session) (*sdk.ListResourceTemplatesResult, error) {
		return s.client.ListResourceTemplates(ctx, &sdk.ListResourceTemplatesParams{Cursor: cursor})
	})
}

func (m *Engine) ListPrompts(ctx context.Context, target *Target) ([]*sdk.Prompt, error) {
	result, err := m.ListPromptsPage(ctx, target, "")
	if err != nil {
		return nil, err
	}
	return result.Prompts, nil
}

func (m *Engine) ListPromptsPage(ctx context.Context, target *Target, cursor string) (*sdk.ListPromptsResult, error) {
	return callUpstream(ctx, m, target, pageRetry(cursor), func(s *Session) (*sdk.ListPromptsResult, error) {
		return s.client.ListPrompts(ctx, &sdk.ListPromptsParams{Cursor: cursor})
	})
}
