package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

type compactOutput struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Role      llm.Role        `json:"role"`
	Status    string          `json:"status"`
	Phase     json.RawMessage `json:"phase"`
	Encrypted *string         `json:"encrypted_content"`
	Content   json.RawMessage `json:"content"`
	Summary   []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	} `json:"summary"`
}

func (c *ResponsesClient) compactEndpoint(ctx context.Context, req *llm.Request) (llm.NativeCheckpoint, error) {
	body, err := c.build(req)
	if err != nil {
		return llm.NativeCheckpoint{}, err
	}
	resp, err := c.client.post(ctx, "/responses/compact", "application/json", req.Headers, body.responsesConversation)
	if err != nil {
		return llm.NativeCheckpoint{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return llm.NativeCheckpoint{}, llm.ProviderFailure(responseFailure(resp))
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return llm.NativeCheckpoint{}, err
	}
	result, err := c.decodeCompactionReplacement(data)
	if err != nil {
		return llm.NativeCheckpoint{}, llm.ProviderHTTPError{Code: "invalid_output", Message: err.Error(), NoRetry: true}
	}
	return result, nil
}

func (c *ResponsesClient) decodeCompactionReplacement(data []byte) (llm.NativeCheckpoint, error) {
	var response struct {
		Object string          `json:"object"`
		Output []compactOutput `json:"output"`
		Usage  *responsesUsage `json:"usage"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return llm.NativeCheckpoint{}, fmt.Errorf("decode compaction response: %w", err)
	}
	if response.Object != "response.compaction" {
		return llm.NativeCheckpoint{}, errors.New("invalid compaction response object")
	}
	result := llm.NativeCheckpoint{Messages: make([]llm.ModelMessage, 0, len(response.Output)), Usage: response.Usage.tokens()}
	var checkpoint bool
	for _, item := range response.Output {
		var message llm.ModelMessage
		var err error
		switch item.Type {
		case "compaction":
			if item.Encrypted == nil || *item.Encrypted == "" {
				return llm.NativeCheckpoint{}, errors.New("compaction output is missing encrypted content")
			}
			message = checkpointMessage(llm.CompactionPart{Provider: c.providerID, ID: item.ID, Encrypted: *item.Encrypted})
			checkpoint = true
		case "reasoning":
			message, err = item.reasoningMessage()
		case "message":
			if item.Role == "developer" {
				continue
			}
			message, err = item.modelMessage()
		default:
			err = fmt.Errorf("unsupported compaction output item %q", item.Type)
		}
		if err != nil {
			return llm.NativeCheckpoint{}, err
		}
		result.Messages = append(result.Messages, message)
	}
	if !checkpoint {
		return llm.NativeCheckpoint{}, errors.New("compaction response did not contain a checkpoint")
	}
	return result, nil
}

func (item compactOutput) reasoningMessage() (llm.ModelMessage, error) {
	message := llm.ModelMessage{Role: llm.RoleAssistant}
	if item.Summary == nil {
		return message, errors.New("compaction reasoning is missing its summary")
	}
	meta := map[string]any{"reasoningEncryptedContent": nil}
	if item.Encrypted != nil {
		meta["reasoningEncryptedContent"] = *item.Encrypted
	}
	if item.ID != "" {
		meta["itemId"] = item.ID
	}
	part := llm.ContentPart{Kind: llm.ContentReasoning, ProviderMetadata: map[string]any{responsesMetadataKey: meta}}
	if len(item.Summary) == 0 {
		message.Content = []llm.ContentPart{part}
	}
	for _, summary := range item.Summary {
		if summary.Type != "summary_text" || summary.Text == nil {
			return message, errors.New("invalid compaction reasoning summary")
		}
		part.Text = *summary.Text
		message.Content = append(message.Content, part)
	}
	return message, nil
}

func (item compactOutput) modelMessage() (llm.ModelMessage, error) {
	message := llm.ModelMessage{Role: item.Role}
	if item.Role != llm.RoleUser && item.Role != llm.RoleAssistant {
		return message, fmt.Errorf("unsupported compaction message role %q", item.Role)
	}
	var parts []struct {
		Type     string  `json:"type"`
		Text     *string `json:"text"`
		ImageURL string  `json:"image_url"`
		FileURL  string  `json:"file_url"`
		FileData string  `json:"file_data"`
		Filename string  `json:"filename"`
		Detail   *string `json:"detail"`
	}
	if err := json.Unmarshal(item.Content, &parts); err != nil || len(parts) == 0 {
		return message, errors.New("invalid compaction message content")
	}
	meta := map[string]any{"type": item.Type}
	if item.ID != "" {
		meta["itemId"] = item.ID
	}
	if item.Status != "" {
		meta["status"] = item.Status
	}
	if len(item.Phase) != 0 {
		switch string(item.Phase) {
		case `"commentary"`, `"final_answer"`, "null":
			meta["phase"] = item.Phase
		default:
			return message, errors.New("invalid compaction message phase")
		}
	}
	message.ProviderMetadata = map[string]any{responsesMetadataKey: meta}
	for _, part := range parts {
		if (part.Type == "input_text" || part.Type == "output_text") && part.Text != nil {
			message.Content = append(message.Content, llm.ContentPart{Kind: llm.ContentText, Text: *part.Text})
			continue
		}
		var media llm.ContentPart
		switch {
		case item.Role == llm.RoleUser && part.Type == "input_image" && part.ImageURL != "":
			media = replacementMedia(part.ImageURL, "image/*")
		case item.Role == llm.RoleUser && part.Type == "input_file" && (part.FileURL == "") != (part.FileData == ""):
			media = replacementMedia(part.FileURL+part.FileData, "application/octet-stream")
			media.Filename = part.Filename
		default:
			return message, fmt.Errorf("unsupported compaction message part %q", part.Type)
		}
		if part.Detail != nil {
			media.ProviderMetadata = map[string]any{responsesMetadataKey: map[string]any{"detail": *part.Detail}}
		}
		message.Content = append(message.Content, media)
	}
	return message, nil
}

func replacementMedia(value, mime string) llm.ContentPart {
	switch {
	case strings.HasPrefix(value, "data:"):
		mediaType, _, _ := strings.Cut(strings.TrimPrefix(value, "data:"), ";base64,")
		mime = mediaType
	case !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://"):
		value = "data:" + mime + ";base64," + value
	}
	return llm.ContentPart{Kind: llm.ContentFile, URL: value, MediaType: mime}
}
