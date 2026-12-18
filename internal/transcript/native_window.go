package transcript

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

type nativeMessage struct {
	ID               string          `json:"id,omitempty"`
	Role             llm.Role        `json:"role"`
	Content          []nativePart    `json:"content"`
	Metadata         json.RawMessage `json:"metadata,omitempty"`
	ProviderMetadata map[string]any  `json:"providerMetadata,omitempty"`
}

type nativePart struct {
	Type             string            `json:"type"`
	Text             *string           `json:"text,omitempty"`
	Filename         string            `json:"filename,omitempty"`
	Media            *nativeMedia      `json:"media,omitempty"`
	Provider         string            `json:"provider,omitempty"`
	ID               string            `json:"id,omitempty"`
	Encrypted        string            `json:"encrypted,omitempty"`
	Name             string            `json:"name,omitempty"`
	Input            json.RawMessage   `json:"input,omitempty"`
	Result           *nativeToolResult `json:"result,omitempty"`
	ProviderMetadata map[string]any    `json:"providerMetadata,omitempty"`
}

type nativeToolResult struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}

type nativeToolContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	URI  string `json:"uri,omitempty"`
	MIME string `json:"mime,omitempty"`
	Name string `json:"name,omitempty"`
}

type nativeMedia struct {
	Source struct {
		Type      string `json:"type"`
		Data      string `json:"data,omitempty"`
		URL       string `json:"url,omitempty"`
		MediaType string `json:"mediaType"`
	} `json:"source"`
}

// EncodeModelMessages projects a request or checkpoint into OpenCode's message shape.
func EncodeModelMessages(messages []llm.ModelMessage, metadata map[string]json.RawMessage) (json.RawMessage, error) {
	window := make([]nativeMessage, 0, len(messages))
	for _, message := range messages {
		row := nativeMessage{ID: message.SourceID, Role: message.Role, Content: make([]nativePart, 0, len(message.Content)),
			Metadata: metadata[message.SourceID], ProviderMetadata: message.ProviderMetadata}
		for _, part := range message.Content {
			encoded, err := encodeModelPart(part)
			if err != nil {
				return nil, err
			}
			row.Content = append(row.Content, encoded)
		}
		window = append(window, row)
	}
	return json.Marshal(window)
}

func encodeModelPart(part llm.ContentPart) (nativePart, error) {
	encoded := nativePart{Type: string(part.Kind), ProviderMetadata: part.ProviderMetadata}
	switch part.Kind {
	case llm.ContentText, llm.ContentReasoning:
		encoded.Text = new(part.Text)
	case llm.ContentFile:
		media := &nativeMedia{}
		media.Source.MediaType = part.MediaType
		if data, ok := strings.CutPrefix(part.URL, "data:"+part.MediaType+";base64,"); ok {
			media.Source.Type, media.Source.Data = "base64", data
		} else {
			media.Source.Type, media.Source.URL = "url", part.URL
		}
		encoded.Type, encoded.Media, encoded.Filename = "media", media, part.Filename
	case llm.ContentToolCall:
		encoded.ID, encoded.Name = part.ToolCallID, part.ToolName
		var err error
		encoded.Input, err = json.Marshal(part.Input)
		return encoded, err
	case llm.ContentToolResult:
		encoded.ID, encoded.Name = part.ToolCallID, part.ToolName
		encoded.Result = encodeNativeToolResult(part)
	case llm.ContentCompaction:
		if part.Checkpoint == nil {
			return nativePart{}, errors.New("missing model checkpoint")
		}
		encoded.ID, encoded.Provider, encoded.Encrypted = part.Checkpoint.ID, part.Checkpoint.Provider, part.Checkpoint.Encrypted
	default:
		return nativePart{}, fmt.Errorf("unsupported model message part %q", part.Kind)
	}
	return encoded, nil
}

func encodeNativeToolResult(part llm.ContentPart) *nativeToolResult {
	var value any = part.Output
	kind := "text"
	switch {
	case part.IsError:
		kind = "error"
	case len(part.ToolFiles) > 0:
		kind = "content"
		items := make([]nativeToolContent, 0, 1+len(part.ToolFiles))
		if part.Output != "" {
			items = append(items, nativeToolContent{Type: "text", Text: part.Output})
		}
		for _, file := range part.ToolFiles {
			items = append(items, nativeToolContent{Type: "file", URI: file.URL, MIME: file.MediaType, Name: file.Filename})
		}
		value = items
	}
	raw, _ := json.Marshal(value)
	return &nativeToolResult{Type: kind, Value: raw}
}

// DecodeModelMessages reads a plugin-edited request or provider checkpoint.
// An empty provider ID disallows encrypted provider state.
func DecodeModelMessages(raw []byte, providerID string) ([]llm.ModelMessage, error) {
	var window []nativeMessage
	if err := json.Unmarshal(raw, &window); err != nil {
		return nil, err
	}
	if window == nil {
		return nil, errors.New("null native checkpoint window")
	}
	messages := make([]llm.ModelMessage, 0, len(window))
	for _, row := range window {
		if row.Content == nil || row.Role != llm.RoleUser && row.Role != llm.RoleAssistant && row.Role != llm.RoleTool && row.Role != llm.RoleSystem {
			return nil, errors.New("unsupported native checkpoint message")
		}
		message := llm.ModelMessage{Role: row.Role, SourceID: row.ID, ProviderMetadata: row.ProviderMetadata}
		for _, part := range row.Content {
			decoded, err := decodeModelPart(part, row.Role, providerID)
			if err != nil {
				return nil, err
			}
			decoded.ProviderMetadata = part.ProviderMetadata
			message.Content = append(message.Content, decoded)
		}
		messages = append(messages, message)
	}
	return messages, nil
}

func decodeModelPart(part nativePart, role llm.Role, providerID string) (llm.ContentPart, error) {
	switch part.Type {
	case "text", "reasoning":
		if part.Text != nil {
			return llm.ContentPart{Kind: llm.ContentKind(part.Type), Text: *part.Text}, nil
		}
	case "tool-call":
		var input map[string]any
		if part.ID != "" && part.Name != "" && json.Unmarshal(part.Input, &input) == nil {
			return llm.ContentPart{Kind: llm.ContentToolCall, ToolCallID: part.ID, ToolName: part.Name, Input: input}, nil
		}
	case "tool-result":
		if part.ID != "" && part.Name != "" && part.Result != nil && json.Valid(part.Result.Value) {
			decoded := llm.ContentPart{Kind: llm.ContentToolResult, ToolCallID: part.ID, ToolName: part.Name,
				IsError: part.Result.Type == "error"}
			if part.Result.Type == "content" {
				var items []nativeToolContent
				if err := json.Unmarshal(part.Result.Value, &items); err != nil {
					return llm.ContentPart{}, err
				}
				var text []string
				for _, item := range items {
					switch item.Type {
					case "text":
						text = append(text, item.Text)
					case "file":
						decoded.ToolFiles = append(decoded.ToolFiles, llm.ContentPart{Kind: llm.ContentFile,
							MediaType: item.MIME, URL: item.URI, Filename: item.Name})
					}
				}
				decoded.Output = strings.Join(text, "\n")
				return decoded, nil
			}
			output := string(part.Result.Value)
			var content string
			if json.Unmarshal(part.Result.Value, &content) == nil {
				output = content
			}
			decoded.Output = output
			return decoded, nil
		}
	case "compaction":
		if role == llm.RoleAssistant && providerID != "" && part.Provider == providerID && part.Encrypted != "" && part.Text == nil {
			return llm.ContentPart{Kind: llm.ContentCompaction, Checkpoint: &llm.CompactionPart{
				Provider: part.Provider, ID: part.ID, Encrypted: part.Encrypted,
			}}, nil
		}
	case "media":
		if part.Media != nil {
			source := part.Media.Source
			switch source.Type {
			case "base64", "bytes":
				if source.MediaType != "" {
					return llm.ContentPart{Kind: llm.ContentFile, MediaType: source.MediaType, Filename: part.Filename,
						URL: "data:" + source.MediaType + ";base64," + source.Data}, nil
				}
			case "url":
				if source.URL != "" && source.MediaType != "" {
					return llm.ContentPart{Kind: llm.ContentFile, MediaType: source.MediaType, Filename: part.Filename, URL: source.URL}, nil
				}
			}
		}
	}
	return llm.ContentPart{}, fmt.Errorf("unreplayable native checkpoint part %q", part.Type)
}
