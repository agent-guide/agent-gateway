package dispatcher

import (
	"net/http"

	llmroutepkg "github.com/agent-guide/agent-gateway/pkg/gateway/llmroute"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

// LLMApiHandler adapts an HTTP API to gateway LLM execution.
type LLMApiHandler interface {
	Name() string
	MatchLLMApi(*http.Request) bool
	PrepareLLMApiRequest(*http.Request) (*PreparedLLMApiRequest, llmroutepkg.RequestRequirements, error)
	ServeLLMApi(http.ResponseWriter, *http.Request, provider.Provider, *PreparedLLMApiRequest) error
}

type ExecutionDisposition string

const (
	ExecutionProvider ExecutionDisposition = "provider"
	ExecutionLocal    ExecutionDisposition = "local"
)

// PreparedLLMApiRequest carries the parsed input for local or provider execution.
type PreparedLLMApiRequest struct {
	Disposition      ExecutionDisposition
	Type             provider.LLMApiRequestType
	ChatRequest      *provider.ChatRequest
	EmbeddingRequest *provider.EmbeddingRequest
	ResponsesRequest *provider.ResponsesRequest
	StreamRequested  bool
	RawRequest       any
}

func (r *PreparedLLMApiRequest) Model() string {
	if r == nil {
		return ""
	}
	switch r.Type {
	case provider.LLMApiRequestTypeEmbedding:
		if r.EmbeddingRequest != nil {
			return r.EmbeddingRequest.Model
		}
	case provider.LLMApiRequestTypeResponses:
		if r.ResponsesRequest != nil {
			return r.ResponsesRequest.Model
		}
	case provider.LLMApiRequestTypeModels:
		return ""
	default:
		if r.ChatRequest != nil {
			return r.ChatRequest.Model
		}
	}
	return ""
}

func (r *PreparedLLMApiRequest) Stream() bool {
	if r == nil {
		return false
	}
	if r.Disposition != ExecutionProvider && r.Disposition != ExecutionLocal {
		return false
	}
	return r.StreamRequested
}

func (r *PreparedLLMApiRequest) IsValid() bool {
	if r == nil {
		return false
	}
	if r.Disposition == ExecutionLocal {
		return r.RawRequest != nil
	}
	if r.Disposition != ExecutionProvider {
		return false
	}
	switch r.Type {
	case provider.LLMApiRequestTypeEmbedding:
		return r.EmbeddingRequest != nil
	case provider.LLMApiRequestTypeResponses:
		return r.ResponsesRequest != nil
	case provider.LLMApiRequestTypeModels:
		return true
	case provider.LLMApiRequestTypeChat:
		return r.ChatRequest != nil
	default:
		return r.ChatRequest != nil || r.EmbeddingRequest != nil || r.ResponsesRequest != nil
	}
}

func (r *PreparedLLMApiRequest) SetModel(model string) {
	if r == nil {
		return
	}
	switch r.Type {
	case provider.LLMApiRequestTypeEmbedding:
		if r.EmbeddingRequest != nil {
			r.EmbeddingRequest.Model = model
		}
	case provider.LLMApiRequestTypeResponses:
		if r.ResponsesRequest != nil {
			r.ResponsesRequest.Model = model
		}
	default:
		if r.ChatRequest != nil {
			r.ChatRequest.Model = model
		}
	}
}
