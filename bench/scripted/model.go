// Package scripted serves deterministic OpenAI chat-completions streams.
package scripted

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Script defines an assistant response independently of the client and request
// order. Delays are relative to the previous chunk. Deltas can carry text,
// reasoning or tool_calls using the OpenAI chat-completions wire format.
type Script struct {
	Model        string  `json:"model"`
	Chunks       []Chunk `json:"chunks"`
	FinishReason string  `json:"finish_reason"`
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
}

// Chunk emits a delta after the specified delay in milliseconds.
type Chunk struct {
	DelayMS int            `json:"delay_ms"`
	Delta   map[string]any `json:"delta"`
}

// Request records the observable input needed to check a workload. It keeps
// structured message content because clients can send strings or content parts.
type Request struct {
	Model    string    `json:"model"`
	Stream   bool      `json:"stream"`
	Messages []Message `json:"messages"`
	Tools    []struct {
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Parameters  json.RawMessage `json:"parameters,omitempty"`
		} `json:"function"`
	} `json:"tools"`
}

// Message captures one input message and its tool calls.
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
}

// ToolCall records the function and arguments requested by the model.
type ToolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type frame struct {
	delay time.Duration
	body  string
}

// Model serves scripted responses and records the requests it receives.
type Model struct {
	id     string
	frames []frame
	after  *toolContinuation
	mu     sync.Mutex
	calls  []Request
}

type toolContinuation struct {
	callID  string
	content []byte
	frames  []frame
}

// NewToolRoundTrip serves the second response once the model sees the matching
// tool result containing the fixture value. Each session can replay the same pair.
func NewToolRoundTrip(call, reply Script, callID, fixtureValue string) (*Model, error) {
	if call.Model != reply.Model || call.FinishReason != "tool_calls" || callID == "" || fixtureValue == "" {
		return nil, fmt.Errorf("tool round trip requires one model, a tool call ID and an expected result")
	}
	first, err := New(call)
	if err != nil {
		return nil, err
	}
	second, err := New(reply)
	if err != nil {
		return nil, err
	}
	first.after = &toolContinuation{callID: callID, content: []byte(fixtureValue), frames: second.frames}
	return first, nil
}

// New builds a loopback model handler from a validated response script.
func New(script Script) (*Model, error) {
	if script.Model == "" || script.FinishReason == "" || len(script.Chunks) == 0 ||
		script.InputTokens < 0 || script.OutputTokens < 0 {
		return nil, fmt.Errorf("script requires a model, chunks, finish reason and nonnegative usage")
	}
	model := &Model{id: script.Model}
	add := func(delay int, choices []map[string]any, usage map[string]int) error {
		body := map[string]any{
			"id": "chatcmpl-scripted", "object": "chat.completion.chunk",
			"created": 1, "model": script.Model, "choices": choices,
		}
		if usage != nil {
			body["usage"] = usage
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		model.frames = append(model.frames, frame{
			delay: time.Duration(delay) * time.Millisecond,
			body:  "data: " + string(encoded) + "\n\n",
		})
		return nil
	}
	choice := func(delta map[string]any, reason any) []map[string]any {
		return []map[string]any{{"index": 0, "delta": delta, "finish_reason": reason}}
	}

	if err := add(0, choice(map[string]any{"role": "assistant"}, nil), nil); err != nil {
		return nil, err
	}
	for _, chunk := range script.Chunks {
		if chunk.DelayMS < 0 || chunk.DelayMS > 60_000 || len(chunk.Delta) == 0 {
			return nil, fmt.Errorf("each scripted delta requires content and a delay from 0 to 60000 ms")
		}
		if err := add(chunk.DelayMS, choice(chunk.Delta, nil), nil); err != nil {
			return nil, err
		}
	}
	if err := add(0, choice(map[string]any{}, script.FinishReason), nil); err != nil {
		return nil, err
	}
	if err := add(0, []map[string]any{}, map[string]int{
		"prompt_tokens": script.InputTokens, "completion_tokens": script.OutputTokens,
		"total_tokens": script.InputTokens + script.OutputTokens,
	}); err != nil {
		return nil, err
	}
	model.frames = append(model.frames, frame{body: "data: [DONE]\n\n"})
	return model, nil
}

// Requests returns the decoded calls observed so far. The returned messages
// should be treated as read-only.
func (m *Model) Requests() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Request(nil), m.calls...)
}

func (m *Model) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "expected POST", http.StatusMethodNotAllowed)
		return
	}
	var req Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid chat completion request", http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.calls = append(m.calls, req)
	m.mu.Unlock()
	if req.Model != m.id || !req.Stream || len(req.Messages) == 0 {
		http.Error(w, "unexpected model, stream setting or empty messages", http.StatusBadRequest)
		return
	}

	frames := m.frames
	last := req.Messages[len(req.Messages)-1]
	if m.after != nil && last.Role == "tool" {
		if last.ToolCallID != m.after.callID || !bytes.Contains(last.Content, m.after.content) {
			http.Error(w, "unexpected tool call ID or result content", http.StatusBadRequest)
			return
		}
		frames = m.after.frames
	}
	w.Header().Set("Content-Type", "text/event-stream")
	controller := http.NewResponseController(w)
	for _, frame := range frames {
		if err := wait(r.Context(), frame.delay); err != nil {
			return
		}
		if _, err := fmt.Fprint(w, frame.body); err != nil {
			return
		}
		if err := controller.Flush(); err != nil {
			return
		}
	}
}

func wait(ctx context.Context, delay time.Duration) error {
	if delay == 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
