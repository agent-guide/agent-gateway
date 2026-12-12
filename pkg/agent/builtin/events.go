package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

type turnResult struct {
	modelSteps  int
	toolSteps   int
	eventCounts map[string]int
	transcript  []*schema.Message
	// interrupt is set when the run suspended on a checkpoint interrupt
	// instead of completing (§5.7.7).
	interrupt *adk.InterruptInfo
}

// runTurn drives one ADK run and maps agent events onto the turn event
// vocabulary. A panicking agent fails the turn, never the gateway process.
func (h *Host) runTurn(ctx context.Context, entry *hostEntry, input []*schema.Message, emit EventSink, opts ...adk.AgentRunOption) (result turnResult, err error) {
	result.eventCounts = map[string]int{}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("builtin agent panicked: %v", r)
		}
	}()
	iter := entry.runner.Run(ctx, input, opts...)
	err = h.driveIter(iter, emit, &result)
	return result, err
}

// resumeTurn continues a checkpointed run with per-interrupt-point resume
// targets.
func (h *Host) resumeTurn(ctx context.Context, entry *hostEntry, requestID string, targets map[string]any, emit EventSink, opts ...adk.AgentRunOption) (result turnResult, err error) {
	result.eventCounts = map[string]int{}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("builtin agent panicked: %v", r)
		}
	}()
	iter, err := entry.runner.ResumeWithParams(ctx, requestID, &adk.ResumeParams{Targets: targets}, opts...)
	if err != nil {
		return result, fmt.Errorf("resume builtin turn: %w", err)
	}
	err = h.driveIter(iter, emit, &result)
	return result, err
}

// driveIter consumes one run's event stream. Interrupt actions are recorded
// on the result rather than treated as errors — the runner has already saved
// the checkpoint by the time the event surfaces.
func (h *Host) driveIter(iter *adk.AsyncIterator[*adk.AgentEvent], emit EventSink, result *turnResult) error {
	countingEmit := func(ev TurnEvent) error {
		result.eventCounts[ev.Event]++
		return emit(ev)
	}
	for {
		event, ok := iter.Next()
		if !ok {
			break
		}
		if event == nil {
			continue
		}
		if event.Err != nil {
			return event.Err
		}
		if event.Action != nil && event.Action.Interrupted != nil {
			result.interrupt = event.Action.Interrupted
			continue
		}
		if event.Output == nil || event.Output.MessageOutput == nil {
			continue
		}
		msg, emitErr := h.emitMessageOutput(event.Output.MessageOutput, countingEmit, result)
		if emitErr != nil {
			return emitErr
		}
		if msg != nil {
			result.transcript = append(result.transcript, msg)
		}
	}
	return nil
}

// emitMessageOutput maps one agent message (streaming or complete) onto turn
// events and returns the complete message for the session transcript.
func (h *Host) emitMessageOutput(out *adk.MessageVariant, emit EventSink, result *turnResult) (*schema.Message, error) {
	msg := out.Message
	if out.IsStreaming {
		var chunks []*schema.Message
		stream := out.MessageStream
		for {
			chunk, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				stream.Close()
				return nil, err
			}
			chunks = append(chunks, chunk)
			if chunk != nil && chunk.Role == schema.Assistant && chunk.Content != "" {
				if err := emit(TurnEvent{Event: EventDelta, Text: chunk.Content}); err != nil {
					stream.Close()
					return nil, err
				}
			}
		}
		stream.Close()
		if len(chunks) == 0 {
			return nil, nil
		}
		merged, err := schema.ConcatMessages(chunks)
		if err != nil {
			return nil, fmt.Errorf("merge streamed message: %w", err)
		}
		msg = merged
	}
	if msg == nil {
		return nil, nil
	}
	switch msg.Role {
	case schema.Assistant:
		result.modelSteps++
		if msg.Content != "" {
			if err := emit(TurnEvent{Event: EventContent, Text: msg.Content}); err != nil {
				return nil, err
			}
		}
		if len(msg.ToolCalls) > 0 {
			if err := emit(TurnEvent{Event: EventToolCall, Data: toolCallsData(msg.ToolCalls)}); err != nil {
				return nil, err
			}
		}
		if usageData := usageEventData(msg); usageData != nil {
			if err := emit(TurnEvent{Event: EventUsage, Data: usageData}); err != nil {
				return nil, err
			}
		}
	case schema.Tool:
		result.toolSteps++
		if err := emit(TurnEvent{Event: EventToolCall, Data: toolResultData(out.ToolName, msg.Content)}); err != nil {
			return nil, err
		}
	}
	return msg, nil
}

func toolCallsData(calls []schema.ToolCall) json.RawMessage {
	type callView struct {
		ID        string `json:"id,omitempty"`
		Name      string `json:"name"`
		Arguments string `json:"arguments,omitempty"`
	}
	views := make([]callView, 0, len(calls))
	for _, c := range calls {
		views = append(views, callView{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
	}
	raw, err := json.Marshal(map[string]any{"calls": views})
	if err != nil {
		return nil
	}
	return raw
}

func toolResultData(toolName, output string) json.RawMessage {
	raw, err := json.Marshal(map[string]any{"name": toolName, "output": output})
	if err != nil {
		return nil
	}
	return raw
}

func usageEventData(msg *schema.Message) json.RawMessage {
	if msg == nil || msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return nil
	}
	u := msg.ResponseMeta.Usage
	if u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0 {
		return nil
	}
	raw, err := json.Marshal(map[string]int{
		"input_tokens":  u.PromptTokens,
		"output_tokens": u.CompletionTokens,
		"total_tokens":  max(u.TotalTokens, u.PromptTokens+u.CompletionTokens),
	})
	if err != nil {
		return nil
	}
	return raw
}
