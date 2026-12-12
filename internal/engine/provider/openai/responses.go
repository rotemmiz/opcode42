package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

// ResponsesClient uses the stateless OpenAI Responses protocol.
type ResponsesClient struct {
	client     *Client
	providerID string
}

// NewResponses builds a Responses client using the same authentication and
// transport settings as the Chat Completions client.
func NewResponses(opts Options, providerID string) *ResponsesClient {
	return &ResponsesClient{client: New(opts), providerID: providerID}
}

// Capability reports the model's configured input and tool capabilities.
func (c *ResponsesClient) Capability() llm.Capability { return c.client.Capability() }

// Stream opens a Responses SSE stream and emits model events.
func (c *ResponsesClient) Stream(ctx context.Context, req *llm.Request) (<-chan llm.Event, error) {
	body, err := c.build(req)
	if err != nil {
		return nil, err
	}
	//nolint:bodyclose // openStream transfers the response body to consume or responseFailure.
	resp, err := c.client.post(ctx, "/responses", req.Headers, body)
	if err != nil {
		return nil, err
	}
	return openStream(ctx, resp, c.consume), nil
}

type responsesRequest struct {
	Model       string           `json:"model"`
	Input       []map[string]any `json:"input"`
	Stream      bool             `json:"stream"`
	Store       bool             `json:"store"`
	Include     []string         `json:"include"`
	Tools       []map[string]any `json:"tools,omitempty"`
	ToolChoice  llm.ToolChoice   `json:"tool_choice,omitempty"`
	MaxOutput   int              `json:"max_output_tokens,omitempty"`
	Temperature *float64         `json:"temperature,omitempty"`
	TopP        *float64         `json:"top_p,omitempty"`
}

func (c *ResponsesClient) build(req *llm.Request) (responsesRequest, error) {
	out := responsesRequest{
		Model: req.Model, Stream: true, Include: []string{"reasoning.encrypted_content"},
		Input: make([]map[string]any, 0, len(req.Messages)+1), MaxOutput: req.MaxOutputTokens,
		Temperature: req.Temperature, TopP: req.TopP,
	}
	if out.Model == "" {
		out.Model = c.client.Model
	}
	if system := strings.Join(req.SystemPrompts, "\n\n"); system != "" {
		out.Input = append(out.Input, developerMessage(system))
	}
	for _, message := range req.Messages {
		var err error
		out.Input, err = c.appendMessage(out.Input, message)
		if err != nil {
			return out, err
		}
	}
	for _, tool := range req.Tools {
		out.Tools = append(out.Tools, map[string]any{"type": "function", "name": tool.Name,
			"description": tool.Description, "parameters": tool.InputSchema, "strict": false})
	}
	if len(out.Tools) != 0 {
		out.ToolChoice = req.ToolChoice
	}
	return out, nil
}

func developerMessage(text string) map[string]any {
	return map[string]any{"type": "message", "role": "developer", "content": text}
}

func (c *ResponsesClient) appendMessage(input []map[string]any, msg llm.ModelMessage) ([]map[string]any, error) {
	if msg.Role == llm.RoleSystem {
		var text []string
		for _, part := range msg.Content {
			if part.Kind == llm.ContentText {
				text = append(text, part.Text)
			}
		}
		return append(input, developerMessage(strings.Join(text, "\n\n"))), nil
	}
	var parts []map[string]any
	flush := func() {
		if len(parts) == 0 {
			return
		}
		message := map[string]any{"type": "message", "role": msg.Role, "content": parts}
		if msg.Role == llm.RoleAssistant {
			message["status"] = "completed"
		}
		input = append(input, message)
		parts = nil
	}
	for _, part := range msg.Content {
		switch part.Kind {
		case llm.ContentText:
			kind := "input_text"
			if msg.Role == llm.RoleAssistant {
				kind = "output_text"
			}
			parts = append(parts, map[string]any{"type": kind, "text": part.Text})
		case llm.ContentFile:
			switch {
			case strings.HasPrefix(part.MediaType, "image/"):
				parts = append(parts, map[string]any{"type": "input_image", "image_url": part.URL})
			case part.MediaType == "application/pdf":
				parts = append(parts, map[string]any{"type": "input_file", "file_data": part.URL, "filename": part.Filename})
			}
		case llm.ContentToolCall:
			flush()
			args, err := json.Marshal(orEmptyObject(part.Input))
			if err != nil {
				return nil, err
			}
			input = append(input, map[string]any{"type": "function_call", "call_id": part.ToolCallID,
				"name": part.ToolName, "arguments": string(args)})
		case llm.ContentToolResult:
			flush()
			input = append(input, map[string]any{"type": "function_call_output", "call_id": part.ToolCallID, "output": part.Output})
		case llm.ContentCompaction:
			flush()
			checkpoint := part.Checkpoint
			if checkpoint == nil || checkpoint.Provider != c.providerID || checkpoint.Encrypted == "" {
				return nil, fmt.Errorf("invalid Responses checkpoint for provider %q", c.providerID)
			}
			item := map[string]any{"type": "compaction", "encrypted_content": checkpoint.Encrypted}
			if checkpoint.ID != "" {
				item["id"] = checkpoint.ID
			}
			input = append(input, item)
		}
	}
	flush()
	return input, nil
}
