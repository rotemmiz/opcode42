package serverv2

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/message"
	"github.com/rotemmiz/opcode42/internal/session"
)

type generatedSessionText struct {
	Text   string         `json:"text"`
	Tokens session.Tokens `json:"tokens"`
	Cost   float64        `json:"cost"`
}

func (runtime *promptRuntime) generate(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := fieldSessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	row, directory, ok := (promptInbox{writer: runtime.writer}).location(w, r, sessionID)
	if !ok {
		return
	}
	value, ok := readV2Payload(w, r, "generate")
	if !ok {
		return
	}
	result, err := runtime.generateText(r.Context(), row, directory, value["prompt"].(string))
	if errors.Is(err, session.ErrNotFound) {
		writeSessionNotFound(w, sessionID)
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, struct {
			apiError
			Service string `json:"service"`
		}{apiError{Tag: "ServiceUnavailableError", Message: err.Error()}, "session generation"})
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[generatedSessionText]{result})
}

func (runtime *promptRuntime) generateText(ctx context.Context, row session.ReadRow, directory, prompt string) (generatedSessionText, error) {
	if runtime.resolver == nil {
		return generatedSessionText{}, errors.New("no model provider is configured")
	}
	variant := ""
	if row.Native != nil && row.Native.Variant != nil {
		variant = *row.Native.Variant
	}
	selected, err := runtime.resolver.Resolve(ctx, directory, row.Agent, row.ProviderID, row.ModelID, variant)
	if err != nil {
		return generatedSessionText{}, err
	}
	preview, err := runtime.writer.sessions.PreviewV2Model(ctx, row.ID, runtime.instructionEnvironment(ctx, row, directory),
		modelContextBoundary(selected))
	if err != nil {
		return generatedSessionText{}, err
	}
	messages, err := modelMessages(preview.Window, 1, true)
	if err != nil {
		return generatedSessionText{}, err
	}
	if preview.Update != "" {
		messages = append(messages, textMessage(llm.RoleSystem, instructionSystemUpdate(preview.Update)))
	}
	request := &llm.Request{
		Model: selected.WireModelID, Messages: append(messages, textMessage(llm.RoleUser, prompt)),
		SystemPrompts: slices.Clone(selected.SystemPrompts), Temperature: selected.Temperature, TopP: selected.TopP,
	}
	if preview.Instructions != "" {
		request.SystemPrompts = append(request.SystemPrompts, preview.Instructions)
	}
	if tools := runtime.tools; tools != nil && selected.Provider.Capability().ToolCalls {
		var scope *mcpLocation
		if tools.mcp != nil {
			scope, err = tools.mcp.forStep(ctx, directory)
			if err != nil {
				return generatedSessionText{}, err
			}
		}
		request.Tools = tools.definitions(ctx, scope)
	}
	if err := runtime.prepareModelRequest(ctx, row, directory, "generate", selected, request); err != nil {
		return generatedSessionText{}, err
	}
	completion, err := generateWithRetry(ctx, selected.Provider, request, nil)
	if err != nil {
		return generatedSessionText{}, err
	}
	result := bufferedResult(selected.Model, completion)
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return result, runtime.recordGenerationUsage(commitCtx, row, result)
}

func bufferedResult(model catalog.Model, completion llm.Completion) generatedSessionText {
	usage := completion.Usage
	tokens := message.TokenCounts{Input: usage.Input, Output: usage.Output, Reasoning: usage.Reasoning}
	tokens.Cache.Read, tokens.Cache.Write = usage.CacheRead, usage.CacheWrite
	return generatedSessionText{
		Text: completion.Text, Cost: catalog.ModelCost(model, tokens),
		Tokens: session.Tokens{Input: usage.Input, Output: usage.Output, Reasoning: usage.Reasoning,
			Cache: session.Cache{Read: usage.CacheRead, Write: usage.CacheWrite}},
	}
}

func textMessage(role llm.Role, text string) llm.ModelMessage {
	return llm.ModelMessage{Role: role, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: text}}}
}

func (runtime *promptRuntime) recordGenerationUsage(ctx context.Context, original session.ReadRow, result generatedSessionText) error {
	writer := runtime.writer
	defer writer.lockMutations()()
	row, err := writer.sessions.GetV2(ctx, original.ID)
	if err != nil {
		return err
	}
	if row.Slug != original.Slug || row.Time.Created != original.Time.Created {
		return session.ErrNotFound
	}
	if _, err := writer.sessions.CommitV2TurnEvent(ctx, row.ID, session.V2TurnChange{Tokens: &result.Tokens, Cost: result.Cost}); err != nil {
		return err
	}
	writer.publishSessionUsage(ctx, row.ID)
	return nil
}

func generateWithRetry(ctx context.Context, provider llm.Provider, request *llm.Request, onDelta func(string) error) (llm.Completion, error) {
	return retryProvider(ctx, func() (llm.Completion, error) {
		return llm.CollectCompletion(ctx, provider, request, onDelta)
	})
}

func retryProvider[T any](ctx context.Context, call func() (T, error)) (T, error) {
	timeouts := 0
	for attempt := 0; ; attempt++ {
		result, err := call()
		if err == nil || attempt == 10 {
			return result, err
		}
		var failure llm.ProviderHTTPError
		var network *net.OpError
		retry := errors.As(err, &failure) && !failure.NoRetry && (failure.Status == http.StatusTooManyRequests || failure.Status >= 500)
		if !retry && !errors.As(err, &network) {
			return result, err
		}
		if network != nil && network.Timeout() {
			if timeouts == 3 {
				return result, err
			}
			timeouts++
		}
		delay := max(min(2*time.Second<<attempt, 10*time.Second), failure.RetryAfter)
		select {
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		case <-time.After(delay):
		}
	}
}
