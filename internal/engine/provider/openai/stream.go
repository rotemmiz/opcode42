package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

// streamChunk is one OpenAI chat-completions SSE chunk.
type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string          `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			Reasoning        string          `json:"reasoning"`
			ToolCalls        []toolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usageChunk `json:"usage"`
}

type toolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type usageChunk struct {
	PromptTokens        float64 `json:"prompt_tokens"`
	CompletionTokens    float64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens float64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens float64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// Stream opens a chat-completions stream and returns a channel of llm.Event.
func (c *Client) Stream(ctx context.Context, req *llm.Request) (<-chan llm.Event, error) {
	//nolint:bodyclose // openStream transfers the response body to consume or responseFailure.
	resp, err := c.post(ctx, "/chat/completions", "text/event-stream", req, c.buildRequest(req))
	if err != nil {
		return nil, err
	}
	return openStream(ctx, resp, c.consume), nil
}

func (c *Client) post(ctx context.Context, route, accept string, req *llm.Request, input any) (*http.Response, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	body, err = encodeRequest(body, c.encoding)
	if err != nil {
		return nil, err
	}
	baseURL := req.BaseURL
	if baseURL == "" {
		baseURL = c.BaseURL
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+route, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", accept)
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	for k, v := range c.Headers {
		httpReq.Header.Set(k, v)
	}
	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	if c.encoding == "gzip" || c.encoding == "zstd" {
		httpReq.Header.Set("Content-Encoding", c.encoding)
	}

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openai stream: %w", err)
	}

	return resp, nil
}

func openStream(ctx context.Context, resp *http.Response, consume func(context.Context, io.ReadCloser, chan<- llm.Event)) <-chan llm.Event {
	if resp.StatusCode != http.StatusOK {
		ch := make(chan llm.Event, 1)
		ch <- responseFailure(resp)
		close(ch)
		return ch
	}
	ch := make(chan llm.Event)
	go consume(ctx, resp.Body, ch)
	return ch
}

func responseFailure(resp *http.Response) llm.Event {
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return llm.Event{
		Type: llm.EventProviderError, StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(body)),
		RetryAfter: llm.HTTPRetryAfter(resp.Header.Get("Retry-After")),
		NoRetry:    resp.Header.Get("X-Should-Retry") == "false",
	}
}

// emit sends ev unless ctx is cancelled; returns false if cancelled.
func emit(ctx context.Context, ch chan<- llm.Event, ev llm.Event) bool {
	select {
	case <-ctx.Done():
		return false
	case ch <- ev:
		return true
	}
}

type toolAccum struct {
	id      string
	name    string
	args    strings.Builder
	started bool
}

// consume parses the SSE body into llm.Events, closing body and ch when done.
func (c *Client) consume(ctx context.Context, body io.ReadCloser, ch chan<- llm.Event) {
	defer close(ch)
	defer func() { _ = body.Close() }()

	if !emit(ctx, ch, llm.Event{Type: llm.EventStepStart}) {
		return
	}

	const textID, reasoningID = "txt_0", "rsn_0"
	var (
		textOpen      bool
		reasoningOpen bool
		toolOrder     []int
		tools         = map[int]*toolAccum{}
		finishReason  string
		usage         *llm.TokenUsage
	)

	reader := bufio.NewReader(body)
	for {
		line, err := reader.ReadString('\n')
		if c.requireFinish && err != nil && err != io.EOF {
			emit(ctx, ch, llm.Event{Type: llm.EventProviderError, Message: "provider stream read failed"})
			return
		}
		if data, ok := sseData(line); ok {
			if data == "[DONE]" {
				break
			}
			var chunk streamChunk
			if jsonErr := json.Unmarshal([]byte(data), &chunk); jsonErr != nil {
				continue // tolerate keep-alive / non-JSON lines
			}
			if chunk.Usage != nil {
				usage = mapUsage(chunk.Usage)
			}
			for _, choice := range chunk.Choices {
				d := choice.Delta
				if d.Content != "" {
					if !textOpen {
						if !emit(ctx, ch, llm.Event{Type: llm.EventTextStart, ID: textID}) {
							return
						}
						textOpen = true
					}
					if !emit(ctx, ch, llm.Event{Type: llm.EventTextDelta, ID: textID, Text: d.Content}) {
						return
					}
				}
				if r := firstNonEmpty(d.ReasoningContent, d.Reasoning); r != "" {
					if !reasoningOpen {
						if !emit(ctx, ch, llm.Event{Type: llm.EventReasoningStart, ID: reasoningID}) {
							return
						}
						reasoningOpen = true
					}
					if !emit(ctx, ch, llm.Event{Type: llm.EventReasoningDelta, ID: reasoningID, Text: r}) {
						return
					}
				}
				for _, tc := range d.ToolCalls {
					if !c.handleToolDelta(ctx, ch, tc, tools, &toolOrder) {
						return
					}
				}
				if choice.FinishReason != "" {
					finishReason = choice.FinishReason
				}
			}
		}
		if err != nil {
			if c.requireFinish && finishReason == "" {
				emit(ctx, ch, llm.Event{Type: llm.EventProviderError, Message: "provider stream ended without a completion marker"})
				return
			}
			break
		}
	}

	if textOpen && !emit(ctx, ch, llm.Event{Type: llm.EventTextEnd, ID: textID}) {
		return
	}
	if reasoningOpen && !emit(ctx, ch, llm.Event{Type: llm.EventReasoningEnd, ID: reasoningID}) {
		return
	}
	if !emitToolCalls(ctx, ch, tools, toolOrder) {
		return
	}
	reason := "stop"
	if finishReason != "" {
		reason = mapFinishReason(finishReason)
	}
	if !emit(ctx, ch, llm.Event{Type: llm.EventStepFinish, Reason: reason, RawReason: finishReason, Usage: usage}) {
		return
	}
	emit(ctx, ch, llm.Event{Type: llm.EventFinish})
}

func emitToolCalls(ctx context.Context, ch chan<- llm.Event, tools map[int]*toolAccum, order []int) bool {
	for _, index := range order {
		tool := tools[index]
		if !emit(ctx, ch, llm.Event{Type: llm.EventToolInputEnd, ID: tool.id}) ||
			!emit(ctx, ch, llm.Event{Type: llm.EventToolCall, ID: tool.id, Name: tool.name, Input: parseArgs(tool.args.String())}) {
			return false
		}
	}
	return true
}

// handleToolDelta accumulates a streamed tool-call fragment, emitting
// tool-input-start on first sight of an index and tool-input-delta per fragment.
func (c *Client) handleToolDelta(ctx context.Context, ch chan<- llm.Event, tc toolCallDelta, tools map[int]*toolAccum, order *[]int) bool {
	acc, ok := tools[tc.Index]
	if !ok {
		acc = &toolAccum{}
		tools[tc.Index] = acc
		*order = append(*order, tc.Index)
	}
	if tc.ID != "" {
		acc.id = tc.ID
	}
	if tc.Function.Name != "" {
		acc.name = tc.Function.Name
	}
	if !acc.started && acc.id != "" && acc.name != "" {
		acc.started = true
		if !emit(ctx, ch, llm.Event{Type: llm.EventToolInputStart, ID: acc.id, Name: acc.name}) {
			return false
		}
	}
	if tc.Function.Arguments != "" {
		acc.args.WriteString(tc.Function.Arguments)
		if !emit(ctx, ch, llm.Event{Type: llm.EventToolInputDelta, ID: acc.id, Delta: tc.Function.Arguments}) {
			return false
		}
	}
	return true
}

// sseData extracts the payload of a "data:" SSE line, or ok=false otherwise.
func sseData(line string) (string, bool) {
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	return strings.TrimSpace(line[len("data:"):]), true
}

// mapFinishReason maps OpenAI finish_reason to the canonical assistant.finish
// values opencode uses (stop, tool-calls, length, content-filter).
func mapFinishReason(r string) string {
	switch r {
	case "tool_calls":
		return "tool-calls"
	case "content_filter":
		return "content-filter"
	default:
		return r
	}
}

// mapUsage converts an OpenAI usage block to neutral token usage. OpenAI folds
// cached input into prompt_tokens and reasoning into completion_tokens, so they
// are split out to avoid double-counting in cost accounting.
func mapUsage(u *usageChunk) *llm.TokenUsage {
	var cached, reasoning float64
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	// Clamp every component to >= 0: a provider that double-reports must not
	// produce negative token counts (and thus negative cost). Mirrors opencode's
	// safe() in session.ts:379-381.
	return &llm.TokenUsage{
		Input:     nonNeg(u.PromptTokens - cached),
		Output:    nonNeg(u.CompletionTokens - reasoning),
		Reasoning: nonNeg(reasoning),
		CacheRead: nonNeg(cached),
	}
}

func nonNeg(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

func parseArgs(s string) map[string]any {
	if strings.TrimSpace(s) == "" {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return map[string]any{}
	}
	return m
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
