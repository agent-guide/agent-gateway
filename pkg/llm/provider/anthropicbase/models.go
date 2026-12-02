package anthropicbase

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

// ListModels retrieves all pages from an Anthropic-compatible models endpoint.
func ListModels(ctx context.Context, client *http.Client, baseURL string, setHeaders func(*http.Request) error, capabilities provider.ModelCapabilities) ([]provider.ModelInfo, error) {
	endpoint, err := url.JoinPath(baseURL, "v1", "models")
	if err != nil {
		return nil, err
	}
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	var models []provider.ModelInfo
	var afterID string
	seen := map[string]bool{}
	const maxPages = 100
	for range maxPages {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		if afterID != "" {
			query := req.URL.Query()
			query.Set("after_id", afterID)
			req.URL.RawQuery = query.Encode()
		}
		if err := setHeaders(req); err != nil {
			return nil, err
		}
		var page ModelsResponse
		if err := provider.FetchModelListPage(client, req, &page); err != nil {
			return nil, err
		}
		if page.Data == nil {
			return nil, fmt.Errorf("model list response is missing a data array")
		}
		for _, model := range page.Data {
			if strings.TrimSpace(model.ID) == "" {
				return nil, fmt.Errorf("model list entry is missing a model ID")
			}
			models = append(models, provider.ModelInfo{
				ID:               model.ID,
				Name:             model.DisplayName,
				DisplayName:      model.DisplayName,
				Capabilities:     capabilities,
				CapabilitySource: provider.ModelCapabilityDefault,
			})
		}
		if !page.HasMore {
			return models, nil
		}
		if page.LastID == "" || seen[page.LastID] {
			return nil, fmt.Errorf("missing or repeated model page cursor")
		}
		afterID = page.LastID
		seen[afterID] = true
	}
	return nil, fmt.Errorf("model list exceeds %d pages", maxPages)
}
