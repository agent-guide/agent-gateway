// Package openai implements the OpenAI provider.
package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/agent-guide/agent-gateway/pkg/llm/provider/einochat"

	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/pkg/httpclient"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider/openaibase"
)

func init() {
	provider.RegisterProviderFactory("openai", New)
	provider.RegisterProviderTypeCapabilities("openai", provider.ProviderTypeCapabilities{
		Dialect:          provider.ProtocolDialectOpenAIChat,
		ProtocolFeatures: map[provider.ProtocolFeature]struct{}{provider.FeatureOpenAIChatStrictTools: {}},
	})
}

type Provider struct {
	*openaibase.Base
}

// New creates a new OpenAI provider.
//
// Optional config.Options keys:
//   - "organization": string → sent as OpenAI-Organization header.
//   - "project":      string → sent as OpenAI-Project header.
func New(config provider.ProviderConfig) (provider.Provider, error) {
	if config.BaseURL == "" {
		config.BaseURL = "https://api.openai.com/v1"
	}
	config.BaseURL = strings.TrimRight(config.BaseURL, "/")
	config.Network.Defaults()
	if _, err := provider.ResponsesNamespaceMode(config.Options); err != nil {
		return nil, err
	}
	if _, err := provider.CompactModeFromOptions(config.Options); err != nil {
		return nil, err
	}

	// Inject OpenAI-specific headers via ExtraHeaders so Base.setHeaders picks them up.
	if config.Network.ExtraHeaders == nil {
		config.Network.ExtraHeaders = make(map[string]string)
	}
	if v, ok := config.Options["organization"]; ok {
		if s, ok := v.(string); ok && s != "" {
			config.Network.ExtraHeaders["OpenAI-Organization"] = s
		}
	}
	if v, ok := config.Options["project"]; ok {
		if s, ok := v.(string); ok && s != "" {
			config.Network.ExtraHeaders["OpenAI-Project"] = s
		}
	}

	return &Provider{Base: openaibase.NewBase(config)}, nil
}

func (p *Provider) Chat(ctx context.Context, req *provider.ChatRequest) (*provider.ChatResponse, error) {
	p.ensureBase()
	return einochat.Generate(ctx, p.ProviderConfig.Network, func() (einomodel.ToolCallingChatModel, []*schema.Message, []einomodel.Option, error) {
		return p.newChatModel(ctx, req)
	})
}

func (p *Provider) StreamChat(ctx context.Context, req *provider.ChatRequest) (*schema.StreamReader[*schema.Message], error) {
	p.ensureBase()
	stream, err := einochat.Stream(ctx, func() (einomodel.ToolCallingChatModel, []*schema.Message, []einomodel.Option, error) {
		return p.newChatModel(ctx, req)
	})
	if err != nil {
		return nil, err
	}
	return requireStreamFinish(ctx, stream), nil
}

func requireStreamFinish(ctx context.Context, stream *schema.StreamReader[*schema.Message]) *schema.StreamReader[*schema.Message] {
	// The upstream SDK treats a closed SSE body as EOF even without a final
	// choice. Do not turn an interrupted answer/tool call into a successful run.
	finished := false
	return schema.StreamReaderWithConvert(stream, func(message *schema.Message) (*schema.Message, error) {
		if message != nil && message.ResponseMeta != nil && message.ResponseMeta.FinishReason != "" {
			finished = true
		}
		return message, nil
	}, schema.WithOnEOF(func() (any, error) {
		// A normal EOF after the final choice remains successful even if the
		// caller cancels between consuming that choice and reading EOF.
		if finished {
			return nil, io.EOF
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("openai: stream ended before finish_reason: %w", io.ErrUnexpectedEOF)
	}))
}

func (p *Provider) CreateResponses(ctx context.Context, req *provider.ResponsesRequest) (*provider.ResponsesResponse, error) {
	p.ensureBase()
	return p.Base.DoCreateResponses(ctx, req)
}

func (p *Provider) StreamResponses(ctx context.Context, req *provider.ResponsesRequest) (*schema.StreamReader[*provider.ResponsesStreamEvent], error) {
	p.ensureBase()
	return p.Base.DoStreamResponses(ctx, req)
}

func (p *Provider) newChatModel(ctx context.Context, req *provider.ChatRequest) (einomodel.ToolCallingChatModel, []*schema.Message, []einomodel.Option, error) {
	state, err := provider.ResolveChatRequest(ctx, p.ProviderConfig, req)
	if err != nil {
		return nil, nil, nil, err
	}

	cfg := &einoopenai.ChatModelConfig{
		BaseURL:    p.ProviderConfig.BaseURL,
		Model:      state.ModelName,
		HTTPClient: httpclient.BuildHTTPClient(p.ProviderConfig.Network),
	}
	cfg.APIKey = provider.APIKeyFromContextOrConfig(ctx, p.ProviderConfig.APIKey)

	chatModel, err := einoopenai.NewChatModel(ctx, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	opts := append([]einomodel.Option(nil), state.Options...)
	extraFields := provider.ChatCompletionsExtraFieldsFromOptions(provider.OpenAIChatCompletionsFields, state.Options...)
	extraFields = replayChatTools(extraFields, state.ProtocolState)
	if p.CCCompat {
		provider.StripCCUnsupportedChatFields(extraFields)
	}
	if len(extraFields) > 0 {
		opts = append(opts, einoopenai.WithExtraFields(extraFields))
	}
	return chatModel, state.Messages, opts, nil
}

func replayChatTools(fields map[string]any, state *provider.ProtocolState) map[string]any {
	if state == nil {
		return fields
	}
	// Eino's ToolInfo cannot express function.strict. Replay the original
	// declarations and choice together on both Generate and Stream.
	var tools []json.RawMessage
	var choice json.RawMessage
	for _, envelope := range state.Envelopes {
		if envelope.Scope != provider.NativeScopeRequest || envelope.Dialect != provider.ProtocolDialectOpenAIChat {
			continue
		}
		switch envelope.Kind {
		case provider.NativeKindToolDefinition:
			tools = append(tools, envelope.Raw)
		case provider.NativeKindToolChoice:
			choice = envelope.Raw
		}
	}
	if len(tools) > 0 {
		if fields == nil {
			fields = make(map[string]any)
		}
		fields["tools"] = tools
		if len(choice) > 0 {
			fields["tool_choice"] = choice
		}
	}
	return fields
}

func (p *Provider) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{
		Streaming:       true,
		Tools:           true,
		Vision:          true,
		Embeddings:      true,
		ContextWindow:   128000,
		MaxOutputTokens: 16384,
	}
}

func (p *Provider) Config() provider.ProviderConfig {
	p.ensureBase()
	return p.ProviderConfig
}

func (p *Provider) ensureBase() {
	if p.Base == nil {
		p.Base = openaibase.NewBase(provider.ProviderConfig{})
	}
}

// Interface guards.
var (
	_ provider.Provider          = (*Provider)(nil)
	_ provider.EmbeddingProvider = (*Provider)(nil)
	_ provider.ResponsesProvider = (*Provider)(nil)
)
