package openai

import (
	"bufio"
	"bytes"
	"cmp"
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
		Delta        streamDelta `json:"delta"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage *usageChunk `json:"usage"`
}

type streamDelta struct {
	Content          string          `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	Reasoning        string          `json:"reasoning"`
	ReasoningText    string          `json:"reasoning_text"`
	ToolCalls        []toolCallDelta `json:"tool_calls"`
}

func (d streamDelta) reasoning(field string, extra map[string]json.RawMessage) (string, string) {
	var configured string
	switch field {
	case "reasoning_content":
		configured = d.ReasoningContent
	case "reasoning":
		configured = d.Reasoning
	case "reasoning_text":
		configured = d.ReasoningText
	default:
		if value := extra[field]; value != nil {
			_ = json.Unmarshal(value, &configured)
		}
	}
	switch {
	case configured != "":
		return configured, field
	case d.ReasoningContent != "":
		return d.ReasoningContent, cmp.Or(field, "reasoning_content")
	case d.Reasoning != "":
		return d.Reasoning, cmp.Or(field, "reasoning")
	default:
		return d.ReasoningText, cmp.Or(field, "reasoning_text")
	}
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

// PostJSON sends a buffered request with the same credentials and headers as a stream.
func (c *Client) PostJSON(ctx context.Context, route string, input any) (json.RawMessage, error) {
	//nolint:bodyclose // readBuffered closes the response.
	resp, err := c.post(ctx, route, "application/json", &llm.Request{}, input)
	if err != nil {
		return nil, err
	}
	return readBuffered(resp, 16<<20)
}

// CallJSON sends a request without a body and reads a provider job response, using the same authentication as PostJSON.
//
//nolint:bodyclose // readBuffered closes the response.
func (c *Client) CallJSON(ctx context.Context, method, route string) (json.RawMessage, error) {
	request := &llm.Request{}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(request, route), nil)
	if err != nil {
		return nil, err
	}
	req.Header = c.requestHeaders(request, "application/json")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	return readBuffered(resp, 64<<20)
}

// PostMedia sends a JSON or multipart provider request and preserves the response media type.
func (c *Client) PostMedia(ctx context.Context, route, contentType string, input []byte) ([]byte, string, error) {
	//nolint:bodyclose // readBuffered closes the response.
	resp, err := c.postPayload(ctx, route, "application/json", contentType, &llm.Request{}, input)
	if err != nil {
		return nil, "", err
	}
	data, err := readBuffered(resp, 64<<20)
	return data, resp.Header.Get("Content-Type"), err
}

func readBuffered(resp *http.Response, limit int64) ([]byte, error) {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, llm.ProviderFailure(responseFailure(resp))
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(raw)) > limit {
		return nil, llm.ProviderHTTPError{Message: "provider response was too large", Status: resp.StatusCode, NoRetry: true}
	}
	return raw, err
}

func (c *Client) post(ctx context.Context, route, accept string, req *llm.Request, input any) (*http.Response, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	return c.postPayload(ctx, route, accept, "application/json", req, body)
}

func (c *Client) postPayload(ctx context.Context, route, accept, contentType string, req *llm.Request, input []byte) (*http.Response, error) {
	body, err := encodeRequest(input, c.encoding)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(req, route), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header = c.requestHeaders(req, accept)
	if contentType != "application/json" {
		httpReq.Header.Set("Content-Type", contentType)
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

func (c *Client) endpoint(req *llm.Request, route string) string {
	baseURL := req.BaseURL
	if baseURL == "" {
		baseURL = c.BaseURL
	}
	return strings.TrimRight(baseURL, "/") + route
}

func (c *Client) requestHeaders(req *llm.Request, accept string) http.Header {
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", accept)
	if c.APIKey != "" {
		headers.Set("Authorization", "Bearer "+c.APIKey)
	}
	for key, value := range c.Headers {
		headers.Set(key, value)
	}
	for key, value := range req.Headers {
		headers.Set(key, value)
	}
	return headers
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
		reasoningMeta map[string]any
		toolOrder     []int
		tools         = map[int]*toolAccum{}
		finishReason  string
		usage         *llm.TokenUsage
	)

	reader := bufio.NewReader(body)
	type customChoice struct {
		Delta map[string]json.RawMessage `json:"delta"`
	}
	customReasoning := false
	switch c.reasoningField {
	case "", "reasoning_content", "reasoning", "reasoning_text":
	default:
		customReasoning = true
	}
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
			raw := []byte(data)
			if jsonErr := json.Unmarshal(raw, &chunk); jsonErr != nil {
				continue // tolerate keep-alive / non-JSON lines
			}
			// Keep typed decoding for the standard fields on the common path.
			var customChoices []customChoice
			if customReasoning {
				var custom struct {
					Choices []customChoice `json:"choices"`
				}
				_ = json.Unmarshal(raw, &custom)
				customChoices = custom.Choices
			}
			if chunk.Usage != nil {
				usage = mapUsage(chunk.Usage)
			}
			for i, choice := range chunk.Choices {
				d := choice.Delta
				var extra map[string]json.RawMessage
				if i < len(customChoices) {
					extra = customChoices[i].Delta
				}
				reasoning, field := d.reasoning(c.reasoningField, extra)
				if reasoning != "" {
					if !reasoningOpen {
						if !emit(ctx, ch, llm.Event{Type: llm.EventReasoningStart, ID: reasoningID}) {
							return
						}
						reasoningOpen = true
						reasoningMeta = map[string]any{"reasoningField": field}
					}
					if !emit(ctx, ch, llm.Event{Type: llm.EventReasoningDelta, ID: reasoningID, Text: reasoning,
						ProviderMetadata: reasoningMeta}) {
						return
					}
				}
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
	reason := "stop"
	if finishReason != "" {
		reason = mapFinishReason(finishReason)
	}
	if !emitToolCalls(ctx, ch, tools, toolOrder, reason == "length") {
		return
	}
	if !emit(ctx, ch, llm.Event{Type: llm.EventStepFinish, Reason: reason, RawReason: finishReason, Usage: usage}) {
		return
	}
	emit(ctx, ch, llm.Event{Type: llm.EventFinish})
}

func emitToolCalls(ctx context.Context, ch chan<- llm.Event, tools map[int]*toolAccum, order []int, truncated bool) bool {
	for _, index := range order {
		tool := tools[index]
		if !emit(ctx, ch, llm.Event{Type: llm.EventToolInputEnd, ID: tool.id}) {
			return false
		}
		var input map[string]any
		err := json.Unmarshal([]byte(tool.args.String()), &input)
		if truncated && (err != nil || input == nil) {
			continue
		}
		if err != nil {
			input = map[string]any{}
		}
		if !emit(ctx, ch, llm.Event{Type: llm.EventToolCall, ID: tool.id, Name: tool.name, Input: input}) {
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
