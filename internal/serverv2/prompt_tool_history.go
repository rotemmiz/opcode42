package serverv2

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

type assistantToolState struct {
	Status   string            `json:"status"`
	Input    json.RawMessage   `json:"input"`
	Content  []json.RawMessage `json:"content,omitempty"`
	Metadata *map[string]any   `json:"metadata,omitempty"`
	Error    *promptFault      `json:"error,omitempty"`
}

func assistantModelMessages(spans []assistantSpan, replayReasoning bool, capability llm.Capability) []llm.ModelMessage {
	assistant := llm.ModelMessage{Role: llm.RoleAssistant}
	var messages []llm.ModelMessage
	for _, span := range spans {
		switch span.Type {
		case "text":
			if span.Text != nil && *span.Text != "" {
				assistant.Content = append(assistant.Content, llm.ContentPart{Kind: llm.ContentText, Text: *span.Text})
			}
		case "reasoning":
			if replayReasoning && span.Native != nil && span.Text != nil && *span.Text != "" {
				assistant.Content = append(assistant.Content, llm.ContentPart{Kind: llm.ContentReasoning, Text: *span.Text,
					ProviderMetadata: map[string]any{"reasoningField": span.Native.Field}})
			}
		case "tool":
			call, result, ok := modelToolParts(span, capability)
			if ok {
				assistant.Content = append(assistant.Content, call)
				messages = append(messages, llm.ModelMessage{Role: llm.RoleTool, Content: []llm.ContentPart{result}})
			}
		}
	}
	if len(assistant.Content) == 0 {
		return nil
	}
	return append([]llm.ModelMessage{assistant}, messages...)
}

func modelToolParts(span assistantSpan, capability llm.Capability) (call, result llm.ContentPart, ok bool) {
	state := span.State
	if span.ID == "" || span.Name == "" || state == nil || (span.Executed != nil && *span.Executed) ||
		(state.Status != "completed" && state.Status != "error") {
		return call, result, false
	}
	var input map[string]any
	if json.Unmarshal(state.Input, &input) != nil {
		return call, result, false
	}
	call = llm.ContentPart{Kind: llm.ContentToolCall, ToolCallID: span.ID, ToolName: span.Name, Input: input}
	var output, transcript []string
	var files []llm.ContentPart
	for _, content := range state.Content {
		var part struct {
			Type string  `json:"type"`
			Text string  `json:"text"`
			MIME string  `json:"mime"`
			URI  string  `json:"uri"`
			Name *string `json:"name"`
		}
		value := string(content)
		err := json.Unmarshal(content, &part)
		if err == nil && part.Type == "text" {
			value = part.Text
		}
		display := value
		if err == nil && part.Type == "file" {
			if transcript == nil {
				transcript = append([]string{}, output...)
			}
			display = recentAttachmentText(part.MIME, part.Name)
			if state.Status == "completed" && strings.HasPrefix(part.URI, "data:"+part.MIME+";base64,") {
				var modality string
				var supported bool
				switch {
				case strings.HasPrefix(part.MIME, "image/"):
					modality, supported = "image", capability.Vision
				case part.MIME == "application/pdf":
					modality, supported = "pdf", capability.PDFInput
				}
				if modality != "" {
					var name string
					if part.Name != nil {
						name = *part.Name
					}
					if supported {
						files = append(files, llm.ContentPart{Kind: llm.ContentFile, MediaType: part.MIME, URL: part.URI, Filename: name})
						transcript = append(transcript, display)
						continue
					}
					value = fmt.Sprintf("ERROR: Cannot read %q (this model does not support %s input). Inform the user.", name, modality)
				}
			}
		}
		if transcript != nil {
			transcript = append(transcript, display)
		}
		output = append(output, value)
	}
	if state.Error != nil {
		output = append(output, state.Error.Message)
		if transcript != nil {
			transcript = append(transcript, state.Error.Message)
		}
	}
	result = llm.ContentPart{
		Kind: llm.ContentToolResult, ToolCallID: span.ID, ToolName: span.Name,
		Output: strings.Join(output, "\n"), IsError: state.Status == "error", ToolFiles: files,
	}
	if transcript != nil {
		result.TranscriptOutput = new(strings.Join(transcript, "\n"))
	}
	if state.Error != nil {
		content := state.Content
		if content == nil {
			content = []json.RawMessage{}
		}
		wire, err := json.Marshal(struct {
			Error   *promptFault      `json:"error"`
			Content []json.RawMessage `json:"content"`
		}{state.Error, content})
		if err == nil {
			if result.TranscriptOutput == nil {
				result.TranscriptOutput = new(result.Output)
			}
			result.Output = string(wire)
		}
	}
	return call, result, true
}

func combineSteeringBatch(messages []llm.ModelMessage, last, batchSize int, synthetic map[int]bool) []llm.ModelMessage {
	first := last - batchSize + 1
	if first < 0 {
		return messages
	}
	batch := messages[first : last+1]
	hasSynthetic := false
	for index, pending := range batch {
		if pending.Role != llm.RoleUser {
			return messages
		}
		hasSynthetic = hasSynthetic || synthetic[first+index]
	}
	if hasSynthetic {
		messages[first].Content = joinSyntheticSteeringBatch(batch)
	} else {
		for _, pending := range batch[1:] {
			messages[first].Content = append(messages[first].Content, pending.Content...)
		}
	}
	return append(messages[:first+1], messages[last+1:]...)
}

func joinSyntheticSteeringBatch(batch []llm.ModelMessage) []llm.ContentPart {
	var content []llm.ContentPart
	for index, message := range batch {
		prefix := "[User]: "
		if index > 0 {
			prefix = "\n\n" + prefix
		}
		for _, part := range message.Content {
			if part.Kind == llm.ContentText {
				part.Text = prefix + part.Text
				prefix = ""
				if last := len(content) - 1; last >= 0 && content[last].Kind == llm.ContentText {
					content[last].Text += part.Text
					continue
				}
			}
			content = append(content, part)
		}
	}
	return content
}
