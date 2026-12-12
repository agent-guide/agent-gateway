package builtin

import (
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

func TestStreamDeltasInheritMessageRole(t *testing.T) {
	for _, buffered := range []bool{false, true} {
		for _, tc := range []struct{ variant, first, last schema.RoleType }{
			{schema.Assistant, schema.Assistant, ""},
			{schema.Assistant, "", ""},
			{"", schema.Assistant, ""},
			{"", "", schema.Assistant},
			{schema.Tool, schema.Tool, ""},
			{"", "", schema.Tool},
		} {
			chunks := []*schema.Message{{Role: tc.first}, {Content: "first"}, {Role: tc.last, Content: " second"}}
			out := &adk.MessageVariant{Role: tc.variant, IsStreaming: true, MessageStream: schema.StreamReaderFromArray(chunks)}
			sink := &collectedEvents{}
			msg, err := emitMessageOutput(out, sink.sink, &turnResult{bufferDeltas: buffered})
			if err != nil {
				t.Fatal(err)
			}
			deltas := sink.byName(EventDelta)
			if tc.variant == schema.Tool || tc.last == schema.Tool {
				if len(deltas) != 0 {
					t.Error("tool output emitted as assistant deltas")
				}
				continue
			}
			if msg.Role != schema.Assistant || len(deltas) != 2 || deltas[0].Text+deltas[1].Text != msg.Content {
				t.Errorf("buffered=%t: deltas=%v content=%q", buffered, deltas, msg.Content)
			}
		}
	}
}
