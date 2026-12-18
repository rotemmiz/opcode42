package openai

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
	const partial = "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
	const finish = "data: {\"choices\":[{\"finish_reason\":\"length\"}]}\n\n"
	readError := errors.New("sensitive reader details")
	cases := []struct {
		name        string
		body        io.Reader
		required    bool
		wantFinish  string
		wantMessage string
	}{
		{name: "early EOF", body: strings.NewReader(partial), required: true, wantMessage: "provider stream ended without a completion marker"},
		{name: "partial frame at EOF", body: strings.NewReader(partial + "data: {\"choices\":"), required: true, wantMessage: "provider stream ended without a completion marker"},
		{name: "read failure after finish reason", body: io.MultiReader(strings.NewReader(partial+finish), iotest.ErrReader(readError)), required: true, wantMessage: "provider stream read failed"},
		{name: "finish reason", body: strings.NewReader(partial + finish), required: true, wantFinish: "length"},
		{name: "done marker", body: strings.NewReader(partial + "data: [DONE]\n\n"), required: true, wantFinish: "stop"},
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
			if tc.wantMessage != "" {
				want = append(want, llm.EventProviderError)
			} else {
				want = append(want, llm.EventTextEnd, llm.EventStepFinish, llm.EventFinish)
			}
			if got := types(events); !slices.Equal(got, want) {
				t.Fatalf("event types = %v, want %v", got, want)
			}
			if tc.wantMessage != "" {
				if got := events[len(events)-1].Message; got != tc.wantMessage {
					t.Fatalf("provider error = %q, want %q", got, tc.wantMessage)
				}
			} else if got := events[len(events)-2].Reason; got != tc.wantFinish {
				t.Fatalf("finish reason = %q, want %q", got, tc.wantFinish)
			}
		})
	}
}
