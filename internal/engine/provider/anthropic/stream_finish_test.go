package anthropic

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

func TestStreamRequireFinish(t *testing.T) {
	const partial = `data: {"type":"message_start","message":{"usage":{"input_tokens":10}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

`
	const tail = `data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":5}}

`
	const stop = "data: {\"type\":\"message_stop\"}\n\n"
	cases := []struct {
		name        string
		body        io.Reader
		required    bool
		wantTextEnd bool
		wantFinish  string
		wantOutput  float64
		wantMessage string
	}{
		{name: "early EOF", body: strings.NewReader(partial), required: true, wantMessage: "provider stream ended without a completion marker"},
		{name: "EOF after stop reason", body: strings.NewReader(partial + tail), required: true, wantTextEnd: true, wantMessage: "provider stream ended without a completion marker"},
		{name: "read failure", body: io.MultiReader(strings.NewReader(partial), iotest.ErrReader(errors.New("sensitive reader details"))), required: true, wantMessage: "provider stream read failed"},
		{name: "message stop", body: strings.NewReader(partial + tail + stop), required: true, wantTextEnd: true, wantFinish: "length", wantOutput: 5},
		{name: "legacy EOF", body: strings.NewReader(partial), wantFinish: "stop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := New(Options{RequireFinish: tc.required})
			ch := make(chan llm.Event)
			go client.consume(t.Context(), io.NopCloser(tc.body), ch)
			var events []llm.Event
			for event := range ch {
				events = append(events, event)
			}
			want := []llm.EventType{llm.EventStepStart, llm.EventTextStart, llm.EventTextDelta}
			if tc.wantTextEnd {
				want = append(want, llm.EventTextEnd)
			}
			if tc.wantMessage != "" {
				want = append(want, llm.EventProviderError)
			} else {
				want = append(want, llm.EventStepFinish, llm.EventFinish)
			}
			if got := types(events); !slices.Equal(got, want) {
				t.Fatalf("event types = %v, want %v", got, want)
			}
			if tc.wantMessage != "" {
				if got := events[len(events)-1].Message; got != tc.wantMessage {
					t.Fatalf("provider error = %q, want %q", got, tc.wantMessage)
				}
				return
			}
			finished := events[len(events)-2]
			if finished.Reason != tc.wantFinish || finished.Usage == nil || finished.Usage.Input != 10 || finished.Usage.Output != tc.wantOutput {
				t.Fatalf("unexpected step finish %+v", finished)
			}
		})
	}
}
