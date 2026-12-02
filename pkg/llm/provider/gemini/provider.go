// Package gemini implements the Google Gemini provider.
package gemini

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	einogemini "github.com/cloudwego/eino-ext/components/model/gemini"
	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"google.golang.org/genai"

	"github.com/agent-guide/agent-gateway/internal/statuserr"
	"github.com/agent-guide/agent-gateway/pkg/httpclient"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

func init() {
	provider.RegisterProviderFactory("gemini", New)
}

type Provider struct {
	provider.ProviderConfig
	genaiClient *genai.Client // cached default client (no credential override)
}

// New creates a new Google Gemini provider.
func New(config provider.ProviderConfig) (provider.Provider, error) {
	if config.BaseURL == "" {
		config.BaseURL = "https://generativelanguage.googleapis.com"
	}
	config.Network.Defaults()

	defaultClient, err := buildGenaiClient(context.Background(), config.APIKey, config.BaseURL, config.Network)
	if err != nil {
		return nil, fmt.Errorf("gemini: init client: %w", err)
	}
	return &Provider{
		ProviderConfig: config,
		genaiClient:    defaultClient,
	}, nil
}

// buildGenaiClient constructs a genai.Client with the given credentials and network config.
// This is the single path for creating Gemini API clients in this package.
func buildGenaiClient(ctx context.Context, apiKey, baseURL string, network httpclient.NetworkConfig) (*genai.Client, error) {
	httpClient := httpclient.BuildHTTPClient(network)
	timeout := network.RequestTimeout()
	return genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:     apiKey,
		HTTPClient: httpClient,
		HTTPOptions: genai.HTTPOptions{
			BaseURL:    baseURL,
			APIVersion: "v1beta",
			Timeout:    &timeout,
		},
	})
}

func (p *Provider) Chat(ctx context.Context, req *provider.ChatRequest) (*provider.ChatResponse, error) {
	return provider.RetryProviderCall(p.ProviderConfig.Network, func() (*provider.ChatResponse, error) {
		chatModel, messages, opts, err := p.newChatModel(ctx, req)
		if err != nil {
			return nil, err
		}
		msg, err := chatModel.Generate(ctx, messages, opts...)
		if err != nil {
			return nil, statuserr.Wrap(normalizeError(err), 502)
		}
		return provider.ChatResponseFromEinoMessage(msg), nil
	})
}

func (p *Provider) StreamChat(ctx context.Context, req *provider.ChatRequest) (*schema.StreamReader[*schema.Message], error) {
	chatModel, messages, opts, err := p.newChatModel(ctx, req)
	if err != nil {
		return nil, err
	}
	stream, err := chatModel.Stream(ctx, messages, opts...)
	if err != nil {
		return nil, statuserr.Wrap(normalizeError(err), 502)
	}
	return stream, nil
}

func (p *Provider) CreateResponses(ctx context.Context, req *provider.ResponsesRequest) (*provider.ResponsesResponse, error) {
	return provider.CreateResponsesViaChat(ctx, p, req)
}

func (p *Provider) StreamResponses(ctx context.Context, req *provider.ResponsesRequest) (*schema.StreamReader[*provider.ResponsesStreamEvent], error) {
	return provider.StreamResponsesViaChat(ctx, p, req)
}

// ListModels fetches available Gemini models from GET /v1beta/models.
func (p *Provider) ListModels(ctx context.Context) ([]provider.ModelInfo, error) {
	endpoint, err := url.JoinPath(p.ProviderConfig.BaseURL, "v1beta", "models")
	if err != nil {
		return nil, fmt.Errorf("gemini: build model list endpoint: %w", err)
	}
	httpClient := httpclient.BuildHTTPClient(p.ProviderConfig.Network)
	defer httpClient.CloseIdleConnections()
	if httpClient.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, httpClient.Timeout)
		defer cancel()
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gemini: build request: %w", err)
	}
	p.setHeaders(httpReq)
	if key := provider.APIKeyFromContextOrConfig(ctx, p.ProviderConfig.APIKey); key != "" {
		httpReq.Header.Set("x-goog-api-key", key)
	}

	var models []provider.ModelInfo
	var pageToken string
	seen := map[string]bool{}
	defaults := provider.ModelCapabilitiesFromProviderSummary(p.Capabilities())
	const maxPages = 100
	for range maxPages {
		req := httpReq.Clone(ctx)
		if pageToken != "" {
			query := req.URL.Query()
			query.Set("pageToken", pageToken)
			req.URL.RawQuery = query.Encode()
		}
		var page ModelsResponse
		if err := provider.FetchModelListPage(httpClient, req, &page); err != nil {
			return nil, fmt.Errorf("gemini: list models: %w", err)
		}
		if page.Models == nil {
			return nil, fmt.Errorf("gemini: model list response is missing a models array")
		}
		for _, model := range page.Models {
			id := strings.TrimPrefix(strings.TrimSpace(model.Name), "models/")
			if strings.TrimSpace(id) == "" {
				return nil, fmt.Errorf("gemini: model list entry is missing a model name")
			}
			caps, source := model.capabilities(defaults)
			models = append(models, provider.ModelInfo{
				ID:               id,
				Name:             model.DisplayName,
				DisplayName:      model.DisplayName,
				Description:      model.Description,
				CapabilitySource: source,
				Capabilities:     caps,
			})
		}
		if page.NextPageToken == "" {
			return models, nil
		}
		if seen[page.NextPageToken] {
			return nil, fmt.Errorf("gemini: repeated model page token")
		}
		pageToken = page.NextPageToken
		seen[pageToken] = true
	}
	return nil, fmt.Errorf("gemini: model list exceeds %d pages", maxPages)
}

func (m ModelData) capabilities(defaults provider.ModelCapabilities) (provider.ModelCapabilities, provider.ModelCapabilitySource) {
	if m.SupportedGenerationMethods == nil && m.InputTokenLimit == 0 && m.OutputTokenLimit == 0 {
		return defaults, provider.ModelCapabilityDefault
	}
	caps := defaults
	if methods := m.SupportedGenerationMethods; methods != nil {
		// Gemini lists generateContent for both unary and streamed generation.
		caps.Streaming = slices.Contains(methods, "generateContent") || slices.Contains(methods, "streamGenerateContent")
		caps.Tools = caps.Streaming && defaults.Tools
		caps.Vision = caps.Streaming && defaults.Vision
		caps.Embeddings = slices.Contains(methods, "embedContent")
	}
	if m.InputTokenLimit > 0 {
		caps.ContextWindow = m.InputTokenLimit
	}
	if m.OutputTokenLimit > 0 {
		caps.MaxOutputTokens = m.OutputTokenLimit
	}
	return caps, provider.ModelCapabilityReported
}

func (p *Provider) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{
		Streaming:       true,
		Tools:           true,
		Vision:          true,
		Embeddings:      true,
		ContextWindow:   1000000,
		MaxOutputTokens: 8192,
	}
}

func (p *Provider) Config() provider.ProviderConfig {
	return p.ProviderConfig
}

func (p *Provider) newChatModel(ctx context.Context, req *provider.ChatRequest) (einomodel.ToolCallingChatModel, []*schema.Message, []einomodel.Option, error) {
	state, err := provider.ResolveChatRequest(ctx, p.ProviderConfig, req)
	if err != nil {
		return nil, nil, nil, err
	}

	// Reuse the cached client for the common path (no credential override).
	// Build a new one only when a per-request credential changes the auth value.
	apiKey := provider.APIKeyFromContextOrConfig(ctx, p.ProviderConfig.APIKey)
	client := p.genaiClient
	if apiKey != strings.TrimSpace(p.ProviderConfig.APIKey) {
		client, err = buildGenaiClient(ctx, apiKey, p.ProviderConfig.BaseURL, p.ProviderConfig.Network)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("gemini: build credential client: %w", err)
		}
	}

	cfg := &einogemini.Config{
		Client: client,
		Model:  state.ModelName,
	}
	chatModel, err := einogemini.NewChatModel(ctx, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	return chatModel, state.Messages, state.Options, nil
}

func (p *Provider) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	for k, v := range p.ProviderConfig.Network.ExtraHeaders {
		req.Header.Set(k, v)
	}
}

var (
	_ provider.Provider          = (*Provider)(nil)
	_ provider.ResponsesProvider = (*Provider)(nil)
)
