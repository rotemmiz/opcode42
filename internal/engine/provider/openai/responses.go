package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

// ResponsesClient encodes requests and decodes model events for OpenAI Responses.
type ResponsesClient struct {
	client             *Client
	providerID         string
	endpointCompaction bool
	serviceTier        string
	reasoning          *responsesReasoning
}

// NewResponses builds a Responses client using the same authentication and
// transport settings as the Chat Completions client.
func NewResponses(opts Options, providerID string) *ResponsesClient {
	client := &ResponsesClient{client: New(opts), providerID: providerID, serviceTier: opts.ServiceTier}
	if opts.ReasoningEffort != "" || opts.ReasoningSummary != "" {
		client.reasoning = &responsesReasoning{Effort: opts.ReasoningEffort, Summary: opts.ReasoningSummary}
	}
	return client
}

// NewEndpointResponses uses the standalone compaction endpoint for this route.
func NewEndpointResponses(opts Options, providerID string) *ResponsesClient {
	client := NewResponses(opts, providerID)
	client.endpointCompaction = true
	return client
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
	resp, err := c.client.post(ctx, "/responses", "text/event-stream", req, body)
	if err != nil {
		return nil, err
	}
	return openStream(ctx, resp, c.consume), nil
}

type responsesConversation struct {
	Model   string           `json:"model"`
	Input   []map[string]any `json:"input"`
	Include []string         `json:"include"`
	Tools   []map[string]any `json:"tools,omitempty"`
}

type responsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type responsesRequest struct {
	responsesConversation
	ServiceTier string              `json:"service_tier,omitempty"`
	CacheKey    string              `json:"prompt_cache_key,omitempty"`
	Reasoning   *responsesReasoning `json:"reasoning,omitempty"`
	Stream      bool                `json:"stream,omitempty"`
	Store       bool                `json:"store"`
	ToolChoice  llm.ToolChoice      `json:"tool_choice,omitempty"`
	MaxOutput   int                 `json:"max_output_tokens,omitempty"`
	Temperature *float64            `json:"temperature,omitempty"`
	TopP        *float64            `json:"top_p,omitempty"`
}

func (c *ResponsesClient) build(req *llm.Request) (responsesRequest, error) {
	out := responsesRequest{
		responsesConversation: responsesConversation{Model: req.Model, Include: []string{"reasoning.encrypted_content"},
			Input: make([]map[string]any, 0, len(req.Messages)+1)},
		Stream: true, MaxOutput: req.MaxOutputTokens, ServiceTier: c.serviceTier, Reasoning: c.reasoning,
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

const responsesMetadataKey = "openresponses"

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
	var parts []any
	metadata, _ := msg.ProviderMetadata[responsesMetadataKey].(map[string]any)
	flush := func() {
		if len(parts) == 0 {
			return
		}
		message := map[string]any{"type": "message", "role": string(msg.Role), "content": parts}
		if id, ok := metadata["itemId"].(string); ok {
			message["id"] = id
		}
		if msg.Role == llm.RoleAssistant {
			message["status"] = "completed"
			if phase, ok := metadata["phase"]; ok {
				message["phase"] = phase
			}
		} else if status, ok := metadata["status"].(string); ok {
			message["status"] = status
		}
		input = append(input, message)
		parts = nil
	}
	reasoning := make(map[string]map[string]any)
	for _, part := range msg.Content {
		switch part.Kind {
		case llm.ContentText:
			kind := "input_text"
			if msg.Role == llm.RoleAssistant {
				kind = "output_text"
			}
			parts = append(parts, map[string]any{"type": kind, "text": part.Text})
		case llm.ContentFile:
			item := responsesMedia(part)
			if item != nil {
				parts = append(parts, item)
			}
		case llm.ContentReasoning:
			flush()
			meta, _ := part.ProviderMetadata[responsesMetadataKey].(map[string]any)
			encrypted, _ := meta["reasoningEncryptedContent"].(string)
			if meta == nil || part.Text == "" && encrypted == "" {
				continue
			}
			id, _ := meta["itemId"].(string)
			item := reasoning[id]
			if item == nil {
				item = map[string]any{"type": "reasoning", "summary": []map[string]any{}}
				if id != "" {
					item["id"], reasoning[id] = id, item
				}
				input = append(input, item)
			}
			if part.Text != "" {
				item["summary"] = append(item["summary"].([]map[string]any), map[string]any{"type": "summary_text", "text": part.Text})
			}
			if value, ok := meta["reasoningEncryptedContent"]; ok {
				item["encrypted_content"] = value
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
			output := any(part.Output)
			if len(part.ToolFiles) > 0 {
				content := make([]map[string]any, 0, 1+len(part.ToolFiles))
				if part.Output != "" {
					content = append(content, map[string]any{"type": "input_text", "text": part.Output})
				}
				for _, file := range part.ToolFiles {
					if item := responsesMedia(file); item != nil {
						content = append(content, item)
					}
				}
				output = content
			}
			input = append(input, map[string]any{"type": "function_call_output", "call_id": part.ToolCallID, "output": output})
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

func responsesMedia(part llm.ContentPart) map[string]any {
	var item map[string]any
	switch {
	case strings.HasPrefix(part.MediaType, "image/"):
		item = map[string]any{"type": "input_image", "image_url": part.URL}
	case part.MediaType != "":
		item = map[string]any{"type": "input_file"}
		if strings.HasPrefix(part.URL, "data:") {
			item["file_data"], item["filename"] = part.URL, firstFilename(part)
		} else {
			item["file_url"] = part.URL
		}
	default:
		return nil
	}
	if meta, ok := part.ProviderMetadata[responsesMetadataKey].(map[string]any); ok {
		if detail, ok := meta["detail"].(string); ok {
			item["detail"] = detail
		}
	}
	return item
}

func firstFilename(part llm.ContentPart) string {
	if part.Filename != "" {
		return part.Filename
	}
	if part.MediaType == "application/pdf" {
		return "document.pdf"
	}
	return "file"
}
