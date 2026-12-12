package transcript

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

type nativeMessage struct {
	ID      string       `json:"id,omitempty"`
	Role    llm.Role     `json:"role"`
	Content []nativePart `json:"content"`
}

type nativePart struct {
	Type      string       `json:"type"`
	Text      *string      `json:"text,omitempty"`
	Filename  string       `json:"filename,omitempty"`
	Media     *nativeMedia `json:"media,omitempty"`
	Provider  string       `json:"provider,omitempty"`
	ID        string       `json:"id,omitempty"`
	Encrypted string       `json:"encrypted,omitempty"`
}

type nativeMedia struct {
	Source struct {
		Type      string `json:"type"`
		Data      string `json:"data,omitempty"`
		URL       string `json:"url,omitempty"`
		MediaType string `json:"mediaType"`
	} `json:"source"`
}

// EncodeNativeWindow writes the OpenCode user and encrypted checkpoint form.
func EncodeNativeWindow(messages []llm.ModelMessage, checkpoint llm.CompactionPart) (json.RawMessage, error) {
	window := make([]nativeMessage, 0, len(messages)+1)
	for _, message := range messages {
		user := nativeMessage{ID: message.SourceID, Role: llm.RoleUser, Content: []nativePart{}}
		for _, part := range message.Content {
			switch part.Kind {
			case llm.ContentText:
				user.Content = append(user.Content, nativePart{Type: "text", Text: new(part.Text)})
			case llm.ContentFile:
				media := &nativeMedia{}
				media.Source.MediaType = part.MediaType
				if data, ok := strings.CutPrefix(part.URL, "data:"+part.MediaType+";base64,"); ok {
					media.Source.Type, media.Source.Data = "base64", data
				} else {
					media.Source.Type, media.Source.URL = "url", part.URL
				}
				user.Content = append(user.Content, nativePart{Type: "media", Media: media, Filename: part.Filename})
			}
		}
		window = append(window, user)
	}
	window = append(window, nativeMessage{Role: llm.RoleAssistant, Content: []nativePart{
		{Type: "compaction", Provider: checkpoint.Provider, ID: checkpoint.ID, Encrypted: checkpoint.Encrypted},
	}})
	return json.Marshal(window)
}

func decodeNativeWindow(raw []byte, providerID string) ([]llm.ModelMessage, error) {
	var window []nativeMessage
	if err := json.Unmarshal(raw, &window); err != nil {
		return nil, err
	}
	if window == nil {
		return nil, errors.New("null native checkpoint window")
	}
	messages := make([]llm.ModelMessage, 0, len(window))
	for _, row := range window {
		if row.Content == nil || row.Role != llm.RoleUser && row.Role != llm.RoleAssistant {
			return nil, errors.New("unsupported native checkpoint message")
		}
		message := llm.ModelMessage{Role: row.Role, SourceID: row.ID}
		for _, part := range row.Content {
			decoded, err := decodeNativePart(part, row.Role, providerID)
			if err != nil {
				return nil, err
			}
			message.Content = append(message.Content, decoded)
		}
		messages = append(messages, message)
	}
	return messages, nil
}

func decodeNativePart(part nativePart, role llm.Role, providerID string) (llm.ContentPart, error) {
	switch part.Type {
	case "text":
		if part.Text != nil {
			return llm.ContentPart{Kind: llm.ContentText, Text: *part.Text}, nil
		}
	case "compaction":
		if role == llm.RoleAssistant && part.Provider == providerID && part.Encrypted != "" && part.Text == nil {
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
