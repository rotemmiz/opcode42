package openai

import (
	"encoding/json"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

// chatRequest is the OpenAI chat-completions request body.
type chatRequest[Message any] struct {
	Model               string         `json:"model"`
	Messages            []Message      `json:"messages"`
	Stream              bool           `json:"stream"`
	StreamOptions       *streamOptions `json:"stream_options,omitempty"`
	Tools               []chatTool     `json:"tools,omitempty"`
	ToolChoice          string         `json:"tool_choice,omitempty"`
	Temperature         *float64       `json:"temperature,omitempty"`
	TopP                *float64       `json:"top_p,omitempty"`
	MaxTokens           int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens int            `json:"max_completion_tokens,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string     `json:"id"`
	Type     string     `json:"type"`
	Index    int        `json:"index,omitempty"`
	Function toolCallFn `json:"function"`
}

type toolCallFn struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function chatToolFunc `json:"function"`
}

type chatToolFunc struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type contentPart struct {
	Type     string         `json:"type"`
	Text     string         `json:"text,omitempty"`
	ImageURL *imageURLField `json:"image_url,omitempty"`
	File     *fileField     `json:"file,omitempty"`
}

type fileField struct {
	Filename string `json:"filename"`
	FileData string `json:"file_data"`
}

type imageURLField struct {
	URL string `json:"url"`
}

// buildRequest renders an llm.Request into the OpenAI wire body.
func (c *Client) buildRequest(req *llm.Request) *chatRequest[any] {
	model := req.Model
	if model == "" {
		model = c.Model
	}
	out := &chatRequest[any]{
		Model:         model,
		Stream:        true,
		StreamOptions: &streamOptions{IncludeUsage: true},
		Temperature:   req.Temperature,
		TopP:          req.TopP,
	}
	if c.useMaxCompletionTokens {
		out.MaxCompletionTokens = req.MaxOutputTokens
	} else {
		out.MaxTokens = req.MaxOutputTokens
	}
	for _, sp := range req.SystemPrompts {
		out.Messages = append(out.Messages, chatMessage{Role: "system", Content: sp})
	}
	var toolFiles []llm.ContentPart
	flushToolFiles := func() {
		if len(toolFiles) > 0 {
			out.Messages = append(out.Messages, chatMessage{Role: "user", Content: c.renderUserContent(toolFiles)})
			toolFiles = toolFiles[:0]
		}
	}
	for _, m := range req.Messages {
		if m.Role == llm.RoleTool {
			for _, part := range m.Content {
				toolFiles = append(toolFiles, part.ToolFiles...)
			}
		} else {
			flushToolFiles()
		}
		out.Messages = append(out.Messages, c.renderMessage(m)...)
	}
	flushToolFiles()
	if req.ToolChoice != "" {
		out.ToolChoice = string(req.ToolChoice)
	}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, chatTool{
			Type:     "function",
			Function: chatToolFunc{Name: t.Name, Description: t.Description, Parameters: t.InputSchema},
		})
	}
	return out
}

// renderMessage flattens one neutral ModelMessage into one or more OpenAI
// messages (a tool-role message expands to one OpenAI tool message per result).
func (c *Client) renderMessage(m llm.ModelMessage) []any {
	switch m.Role {
	case llm.RoleTool:
		var out []any
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolResult {
				continue
			}
			out = append(out, chatMessage{Role: "tool", ToolCallID: p.ToolCallID, Content: p.Output})
		}
		return out
	case llm.RoleAssistant:
		msg := chatMessage{Role: "assistant"}
		var reasoning map[string]any
		var text string
		for _, p := range m.Content {
			switch p.Kind {
			case llm.ContentText:
				text += p.Text
			case llm.ContentReasoning:
				field, _ := p.ProviderMetadata["reasoningField"].(string)
				if p.Text == "" || !validReasoningField(field) {
					continue
				}
				if c.reasoningField != "" {
					field = c.reasoningField
				}
				if reasoning == nil {
					reasoning = make(map[string]any, 4)
				}
				previous, _ := reasoning[field].(string)
				reasoning[field] = previous + p.Text
			case llm.ContentToolCall:
				args, _ := json.Marshal(orEmptyObject(p.Input))
				msg.ToolCalls = append(msg.ToolCalls, toolCall{
					ID: p.ToolCallID, Type: "function",
					Function: toolCallFn{Name: p.ToolName, Arguments: string(args)},
				})
			}
		}
		if text != "" || len(reasoning) != 0 {
			msg.Content = text
		}
		if reasoning == nil && c.requireReasoning {
			field := c.reasoningField
			if field == "" {
				field = "reasoning_content"
			}
			reasoning = map[string]any{field: ""}
		}
		if reasoning != nil {
			reasoning["role"], reasoning["content"] = msg.Role, msg.Content
			if len(msg.ToolCalls) != 0 {
				reasoning["tool_calls"] = msg.ToolCalls
			}
			return []any{reasoning}
		}
		return []any{msg}
	default: // user / system
		return []any{chatMessage{Role: string(m.Role), Content: c.renderUserContent(m.Content)}}
	}
}

func validReasoningField(field string) bool {
	switch field {
	case "", "role", "content", "tool_calls", "tool_call_id":
		return false
	default:
		return true
	}
}

// renderUserContent returns a plain string when the message is text-only, else a
// parts array carrying separate entries for attachments.
func (c *Client) renderUserContent(parts []llm.ContentPart) any {
	hasFile := false
	for _, p := range parts {
		if p.Kind == llm.ContentFile {
			hasFile = true
			break
		}
	}
	if !hasFile {
		var text string
		for _, p := range parts {
			if p.Kind == llm.ContentText {
				text += p.Text
			}
		}
		return text
	}
	var out []contentPart
	for _, p := range parts {
		switch p.Kind {
		case llm.ContentText:
			out = append(out, contentPart{Type: "text", Text: p.Text})
		case llm.ContentFile:
			if c.encodePDF && p.MediaType == "application/pdf" {
				filename := p.Filename
				if filename == "" {
					filename = "document.pdf"
				}
				out = append(out, contentPart{Type: "file", File: &fileField{Filename: filename, FileData: p.URL}})
				continue
			}
			out = append(out, contentPart{Type: "image_url", ImageURL: &imageURLField{URL: p.URL}})
		}
	}
	return out
}

func orEmptyObject(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
