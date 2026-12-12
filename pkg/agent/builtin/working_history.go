package builtin

import (
	"context"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

// Only the root receives definition middlewares. AfterAgent exposes the
// final ADK state, including any compactions before a checkpoint and the
// messages produced since. Failed or suspended segments never publish it.
type workingHistoryHandler struct {
	*adk.BaseChatModelAgentMiddleware
}
type workingHistoryKey struct{}
type workingHistory struct {
	mu      sync.Mutex
	history []*schema.Message
}

func (*workingHistoryHandler) AfterAgent(ctx context.Context, state *adk.ChatModelAgentState) (context.Context, error) {
	if h, _ := ctx.Value(workingHistoryKey{}).(*workingHistory); h != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.history = nil
		for _, m := range state.Messages {
			if m != nil && m.Role != schema.System {
				h.history = append(h.history, m)
			}
		}
	}
	return ctx, nil
}

func (h *workingHistory) messages() []*schema.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.history
}
