package dispatcher

import (
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

func TestPreparedLLMApiRequestRejectsUnknownExecutionDisposition(t *testing.T) {
	request := &PreparedLLMApiRequest{
		Type:        provider.LLMApiRequestTypeChat,
		ChatRequest: &provider.ChatRequest{},
	}
	if request.IsValid() {
		t.Fatal("request without execution disposition was accepted")
	}
	request.Disposition = ExecutionDisposition("future")
	if request.IsValid() {
		t.Fatal("request with unknown execution disposition was accepted")
	}
}
