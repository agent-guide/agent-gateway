package builtin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"

	"github.com/agent-guide/agent-gateway/pkg/agent"
)

type turnResult struct {
	bufferDeltas bool
	routeVersion string
	modelSteps   int
	toolSteps    int
	eventCounts  map[string]int
	// Complete exchange from the initial user message through all segments.
	transcript turnTranscript
	interrupt  *adk.InterruptInfo
}

// Parallel agents can interleave their events, including across an interrupt.
// Keep SSE in arrival order but attach each tool response to the assistant
// message that requested it. Call IDs are local to a branch.
type turnTranscript []exchange

type exchange struct {
	message *schema.Message
	path    []adk.RunStep
	agent   string
	results []*schema.Message
}

func (t *turnTranscript) record(event *adk.AgentEvent, msg *schema.Message) {
	if msg.Role == schema.Tool {
		for i := len(*t) - 1; i >= 0; i-- {
			e := &(*t)[i]
			if len(e.message.ToolCalls) == 0 || e.agent != event.AgentName || !slices.Equal(e.path, event.RunPath) {
				continue
			}
			for _, call := range e.message.ToolCalls {
				if call.ID == msg.ToolCallID {
					e.results = append(e.results, msg)
					return
				}
			}
			break
		}
	}
	e := exchange{message: msg}
	if len(msg.ToolCalls) > 0 {
		e.agent = event.AgentName
		e.path = slices.Clone(event.RunPath)
	}
	*t = append(*t, e)
}

func (t turnTranscript) appendTo(history []*schema.Message) []*schema.Message {
	for _, e := range t {
		history = append(history, e.message)
		history = append(history, e.results...)
	}
	return history
}

// driveIter consumes one run's event stream. Interrupt actions are recorded
// on the result rather than treated as errors — the runner has already saved
// the checkpoint by the time the event surfaces.
func driveIter(iter *adk.AsyncIterator[*adk.AgentEvent], emit EventSink, result *turnResult) error {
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
		var retry *adk.WillRetryError
		if errors.As(event.Err, &retry) {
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
		msg, emitErr := emitMessageOutput(event.Output.MessageOutput, countingEmit, result)
		if errors.As(emitErr, &retry) {
			continue
		}
		if emitErr != nil {
			return emitErr
		}
		if msg != nil {
			result.transcript.record(event, msg)
		}
	}
	return nil
}

// emitMessageOutput maps one agent message (streaming or complete) onto turn
// events and returns the complete message for the session transcript.
func emitMessageOutput(out *adk.MessageVariant, emit EventSink, result *turnResult) (*schema.Message, error) {
	msg := out.Message
	if out.IsStreaming {
		// The variant or a later chunk can identify the role. Keep text
		// pending until we know it belongs to the assistant.
		role := out.Role
		var chunks []*schema.Message
		sent := 0
		flushDeltas := func() error {
			if role != schema.Assistant {
				return nil
			}
			for _, chunk := range chunks[sent:] {
				if chunk != nil && chunk.Content != "" {
					if err := emit(TurnEvent{Event: EventDelta, Text: chunk.Content}); err != nil {
						return err
					}
				}
			}
			sent = len(chunks)
			return nil
		}
		stream := out.MessageStream
		defer stream.Close()
		for {
			chunk, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if role == "" && chunk != nil {
				role = chunk.Role
			}
			chunks = append(chunks, chunk)
			if !result.bufferDeltas {
				if err := flushDeltas(); err != nil {
					return nil, err
				}
			}
		}
		if len(chunks) == 0 {
			return nil, nil
		}
		merged, err := schema.ConcatMessages(chunks)
		if err != nil {
			return nil, fmt.Errorf("merge streamed message: %w", err)
		}
		if merged.Role == "" {
			merged.Role = role
		}
		if err := flushDeltas(); err != nil {
			return nil, err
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

// A retry verdict can arrive only at EOF. Buffer the current message on
// retry-enabled graphs so a rejected attempt never becomes visible.
func usesRetry(model *agent.BuiltinModel, t *agent.BuiltinTopology) bool {
	if model != nil && model.Retry != nil && model.Retry.MaxRetries > 0 {
		return true
	}
	if t != nil {
		for _, sub := range t.SubAgents {
			if usesRetry(sub.Model, sub.Topology) {
				return true
			}
		}
	}
	return false
}
