package serverv2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

func modelContextBoundary(selected v2provider.Selection) transcript.ContextBoundary {
	if _, ok := selected.Provider.(llm.NativeCompactor); ok {
		return transcript.ModelContext(selected.ProviderID, selected.ModelID)
	}
	return transcript.LocalContext
}

func (turn promptExecution) writeNativeCheckpoint(ctx context.Context, work *compactionRecord, selected v2provider.Selection,
	request llm.Request, history transcript.ContextWindow, keep int, buffer any, overflowInput int) error {
	provider, ok := selected.Provider.(llm.NativeCompactor)
	if !ok {
		return promptFault{Type: "provider.unsupported-operation", Message: "The selected provider cannot produce native checkpoints"}
	}
	capability := selected.Provider.Capability()
	users, err := turn.retainedNativeUsers(ctx, keep, capability)
	if err != nil {
		return err
	}
	if tools := turn.runtime.tools; tools != nil && capability.ToolCalls {
		var scope *mcpLocation
		if tools.mcp != nil {
			scope, err = tools.mcp.forStep(ctx, turn.directory())
			if err != nil {
				return err
			}
		}
		request.Tools = tools.definitions(ctx, scope)
	}
	request.MaxOutputTokens = selected.Model.Limit.Output
	type nativeReply struct {
		checkpoint llm.CompactionPart
		usage      *llm.TokenUsage
	}
	var result nativeReply
	err = deliverCompaction(selected, request, history, "", buffer, 0, overflowInput, func(request llm.Request, _ int) error {
		var err error
		result, err = retryProvider(ctx, func() (nativeReply, error) {
			checkpoint, usage, err := provider.Compact(ctx, &request)
			return nativeReply{checkpoint: checkpoint, usage: usage}, err
		})
		return err
	})
	if err != nil {
		var failure llm.ProviderHTTPError
		if errors.As(err, &failure) {
			switch {
			case failure.Code == "invalid_output":
				return promptFault{Type: "provider.invalid-output", Message: failure.Message}
			case failure.Status == http.StatusTooManyRequests:
				return promptFault{Type: "provider.rate-limit", Message: failure.Message, Status: failure.Status,
					Response: &promptFaultResponse{Body: failure.Body}}
			}
		}
		return err
	}
	if result.usage != nil {
		if err := turn.recordCompactionUsage(ctx, work, selected, *result.usage); err != nil {
			return err
		}
	}
	window, err := transcript.EncodeNativeWindow(users, result.checkpoint)
	if err != nil {
		return err
	}
	work.Native = &nativeCompaction{Messages: window}
	return nil
}

type promptFile struct {
	Data string `json:"data"`
	MIME string `json:"mime"`
	Name string `json:"name"`
}

func (file promptFile) modelPart() (llm.ContentPart, error) {
	if strings.HasPrefix(file.MIME, "text/") || file.MIME == "application/json" {
		data, err := base64.StdEncoding.DecodeString(file.Data)
		if err != nil {
			return llm.ContentPart{}, fmt.Errorf("decode text attachment %q: %w", file.Name, err)
		}
		return llm.ContentPart{Kind: llm.ContentText, Text: string(data)}, nil
	}
	return llm.ContentPart{Kind: llm.ContentFile, MediaType: file.MIME,
		URL: "data:" + file.MIME + ";base64," + file.Data, Filename: file.Name}, nil
}

func (turn promptExecution) retainedNativeUsers(ctx context.Context, keep int, capability llm.Capability) ([]llm.ModelMessage, error) {
	window, err := turn.runtime.history.Context(ctx, turn.row.ID, transcript.LocalContext)
	if err != nil {
		return nil, err
	}
	var messages []llm.ModelMessage
	for index := len(window.Entries) - 1; keep > 0 && index >= 0; index-- {
		entry := window.Entries[index]
		if entry.Type != "user" {
			continue
		}
		raw, err := projectHistoryEntry(entry, livePromptText{})
		if err != nil {
			return nil, err
		}
		var user struct {
			Text  string       `json:"text"`
			Files []promptFile `json:"files"`
		}
		if err := json.Unmarshal(raw, &user); err != nil {
			return nil, err
		}
		message := textMessage(llm.RoleUser, user.Text)
		message.SourceID = entry.ID
		for _, file := range user.Files {
			part, err := file.modelPart()
			if err != nil {
				return nil, err
			}
			if part.Kind == llm.ContentFile {
				switch {
				case strings.HasPrefix(part.MediaType, "image/"):
					if !capability.Vision {
						continue
					}
				case part.MediaType == "application/pdf":
					if !capability.PDFInput {
						continue
					}
				default:
					continue
				}
			}
			message.Content = append(message.Content, part)
		}
		keep -= compactionMessageTokens([]llm.ModelMessage{message})
		if keep < 0 {
			break
		}
		messages = append(messages, message)
	}
	slices.Reverse(messages)
	return messages, nil
}
