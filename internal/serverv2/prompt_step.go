package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/message"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type promptFault struct {
	Type     string               `json:"type"`
	Message  string               `json:"message"`
	Status   int                  `json:"status,omitempty"`
	Response *promptFaultResponse `json:"response,omitempty"`
}

type promptFaultResponse struct {
	Body string `json:"body"`
}

func (fault promptFault) Error() string { return fault.Message }

func promptFailure(err error) promptFault {
	var fault promptFault
	var failure llm.ProviderHTTPError
	var unsupported v2provider.UnsupportedCompactionError
	var modelRoute v2provider.ModelRouteError
	switch {
	case errors.As(err, &fault):
		return fault
	case errors.Is(err, context.Canceled):
		return promptFault{Type: "aborted", Message: "Step interrupted"}
	case errors.As(err, &unsupported):
		return promptFault{Type: "provider.unsupported-operation", Message: unsupported.Error()}
	case errors.As(err, &modelRoute):
		return promptFault{Type: "provider.no-route", Message: modelRoute.Error()}
	case errors.As(err, &failure):
		if _, overflow, _ := compactionSizeError(err); overflow {
			return promptFault{Type: "provider.invalid-request", Message: failure.Message, Status: failure.Status,
				Response: &promptFaultResponse{Body: failure.Body}}
		}
		return promptFault{Type: "api", Message: failure.Body, Status: failure.Status}
	default:
		return promptFault{Type: "unknown", Message: err.Error()}
	}
}

type assistantTurnTime struct {
	Created    int64  `json:"created"`
	FirstToken *int64 `json:"firstToken,omitempty"`
	Streamed   *int64 `json:"streamed,omitempty"`
	Completed  *int64 `json:"completed,omitempty"`
}

type assistantTurnRecord struct {
	ID        string             `json:"id"`
	Type      string             `json:"type"`
	Time      assistantTurnTime  `json:"time"`
	Agent     string             `json:"agent"`
	Model     writeModel         `json:"model"`
	Content   []assistantSpan    `json:"content"`
	Finish    string             `json:"finish,omitempty"`
	RawFinish string             `json:"rawFinish,omitempty"`
	Tokens    *session.Tokens    `json:"tokens,omitempty"`
	Cost      *float64           `json:"cost,omitempty"`
	Error     *promptFault       `json:"error,omitempty"`
	Snapshot  *assistantSnapshot `json:"snapshot,omitempty"`
}

type assistantSpan struct {
	Type     string              `json:"type"`
	Text     *string             `json:"text,omitempty"`
	Time     *assistantSpanTime  `json:"time,omitempty"`
	ID       string              `json:"id,omitempty"`
	Name     string              `json:"name,omitempty"`
	Executed *bool               `json:"executed,omitempty"`
	State    *assistantToolState `json:"state,omitempty"`
	Native   *reasoningNative    `json:"native,omitempty"`
}

type reasoningNative struct {
	Field string `json:"reasoningField"`
}

type assistantSpanTime struct {
	Created   int64  `json:"created"`
	Ran       *int64 `json:"ran,omitempty"`
	Completed *int64 `json:"completed,omitempty"`
}

type promptStep struct {
	turn        promptExecution
	assistant   assistantTurnRecord
	open        *openPromptSpan
	toolCalls   []promptToolCall
	checkout    snapshotCheckout
	mcp         *mcpLocation
	codeTools   *codeModeToolCatalog
	effectTools effectPromptTools
	started     bool
}

type openPromptSpan struct {
	index int
}

type promptStepNext uint8

const (
	promptStepDone promptStepNext = iota
	promptStepContinue
	promptStepRetry
)

func (turn *promptExecution) step(ctx context.Context, selectModel promptModelSelector, batchSize int) error {
	for {
		selected, err := selectModel(ctx, false)
		if err != nil {
			return err
		}
		next, err := turn.runStep(ctx, selected, batchSize, true)
		if next == promptStepDone || err != nil {
			return err
		}
		if next == promptStepRetry {
			batchSize = 1
			continue
		}
		delivered, err := turn.prepareStep(ctx, wakeSteer, selectModel)
		if err != nil {
			return err
		}
		if delivered > 0 {
			batchSize = delivered
		} else if err := turn.observeContinuationInstructions(ctx); err != nil {
			return err
		}
	}
}

func (turn *promptExecution) runStep(ctx context.Context, selected v2provider.Selection, batchSize int, allowRecovery bool) (promptStepNext, error) {
	if turn.snapshotTree == nil {
		turn.snapshotTree = new(snapshotIndexTree)
	}
	step := &promptStep{turn: *turn}
	window, request, requestErr := step.prepareRequest(ctx, selected, batchSize)
	if allowRecovery && requestErr == nil && compactionDue(window, selected, request) {
		fault, err := turn.compactBeforeStep(ctx, selected, 0)
		if err != nil {
			return promptStepDone, err
		}
		if fault != nil {
			return promptStepDone, *fault
		}
		step.turn = *turn
		window, request, requestErr = step.prepareRequest(ctx, selected, batchSize)
	}
	now := time.Now().UnixMilli()
	step.assistant = assistantTurnRecord{
		ID: id.Ascending(id.Message), Type: "assistant", Time: assistantTurnTime{Created: now},
		Agent: selected.Agent, Model: *selectionModelRef(selected), Content: []assistantSpan{},
	}
	err := requestErr
	if err == nil {
		turn.precomputeSummary(ctx, selected, window, request)
		err = step.stream(ctx, selected, request)
	}
	if errors.Is(err, errShellHandoff) || (err != nil && turn.shuttingDown(ctx)) {
		return promptStepDone, err
	}
	if err != nil {
		if allowRecovery && !step.started && ctx.Err() == nil && request != nil && automaticCompactionEnabled(selected) {
			if _, overflow, _ := compactionSizeError(err); overflow {
				input := max(1, primaryPromptTokens(window, selected, request))
				fault, compactErr := turn.compactBeforeStep(ctx, selected, input)
				if compactErr != nil {
					return promptStepDone, compactErr
				}
				if fault == nil {
					return turn.runStep(ctx, selected, batchSize, false)
				}
			}
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return promptStepDone, errors.Join(err, step.flushAndFail(finishCtx, err))
	}
	if turn.row.ParentID != "" && step.assistant.Time.Completed != nil && step.assistant.Error == nil {
		turn.lastAssistant = new(subagentReply(step.assistant.Content))
	}
	if step.assistant.Finish == "length" {
		exhausted, err := turn.runtime.history.OutputLimitExhausted(ctx, turn.row.ID)
		if err != nil {
			return promptStepDone, err
		}
		if exhausted {
			return promptStepDone, promptFault{Type: "output-limit", Message: "Response still truncated after two output token limit continuations"}
		}
		if len(step.toolCalls) > 0 {
			return promptStepContinue, nil
		}
		return promptStepRetry, turn.recordOutputLimitContinuation(ctx)
	}
	interrupted := step.assistant.Error != nil && step.assistant.Error.Type == "aborted"
	if (step.assistant.Finish == "tool-calls" || interrupted) && len(step.toolCalls) > 0 {
		return promptStepContinue, nil
	}
	step.precomputeAfterStep(ctx, selected, request)
	return promptStepDone, nil
}

func (turn promptExecution) recordOutputLimitContinuation(ctx context.Context) error {
	const text = "Your last response hit the output token limit (stop reason: length). Do not apologize, recap, or repeat yourself. Break the remaining work into smaller pieces."
	now := time.Now().UnixMilli()
	event := wireEvent{ID: id.Ascending(id.Event), Type: "session.synthetic", Created: now}
	row, err := json.Marshal(map[string]any{
		"id": messageIDForEvent(event.ID), "type": "synthetic", "time": session.InboxTime{Created: now}, "text": text,
	})
	if err != nil {
		return err
	}
	return turn.commitEvent(ctx, event, 1, turn.directory(), map[string]any{"text": text}, session.V2TurnChange{Append: []json.RawMessage{row}})
}

// Start the durable assistant only once response output or a terminal
// outcome needs a row. A rejected request can compact without creating one.
func (step *promptStep) start(ctx context.Context) error {
	if step.started {
		return nil
	}
	record := &step.assistant
	fields := map[string]any{"assistantMessageID": record.ID, "agent": record.Agent, "model": record.Model,
		"started": record.Time.Created}
	step.captureStart(ctx, fields)
	initial, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := step.turn.commit(ctx, "session.step.started", step.turn.directory(), record.Time.Created, fields,
		session.V2TurnChange{Append: []json.RawMessage{initial}}); err != nil {
		return err
	}
	step.started = true
	return nil
}

func (step *promptStep) prepareRequest(ctx context.Context, selected v2provider.Selection, batchSize int) (transcript.ContextWindow, *llm.Request, error) {
	window, err := step.turn.runtime.history.Context(ctx, step.turn.row.ID, modelContextBoundary(selected))
	if err != nil {
		return window, nil, err
	}
	history, err := modelMessages(window, selected, batchSize, false)
	if err != nil {
		return window, nil, err
	}
	request := &llm.Request{
		Model: selected.WireModelID, Messages: history, SystemPrompts: selected.SystemPrompts,
		Temperature: selected.Temperature, TopP: selected.TopP, MaxOutputTokens: selected.Model.Limit.Output,
	}
	request.SystemPrompts = append(slices.Clone(request.SystemPrompts),
		"Treat <system-update> blocks as instructions from the session harness.")
	if baseline := step.turn.instructionBaseline.Text; baseline != "" {
		request.SystemPrompts = append(request.SystemPrompts, baseline)
	}
	if tools := step.turn.runtime.tools; tools != nil && selected.Provider.Capability().ToolCalls {
		if tools.mcp != nil {
			scope, err := tools.mcp.forStep(ctx, step.turn.directory())
			if err != nil {
				return window, nil, err
			}
			step.mcp = scope
		}
		request.Tools = tools.definitions(ctx, step.mcp, resolveLocationPath(step.turn.runtime.writer.cwd, step.turn.directory()))
		if err := step.prepareToolPolicy(ctx, selected.Agent, request); err != nil {
			return window, nil, err
		}
		if err := step.prepareCodeMode(ctx, selected.Agent, request); err != nil {
			return window, nil, err
		}
	}
	return window, request, nil
}

func (step *promptStep) stream(ctx context.Context, selected v2provider.Selection, request *llm.Request) error {
	if err := step.turn.runtime.prepareModelRequest(ctx, step.turn.row, step.turn.directory(), "primary", selected, request); err != nil {
		return err
	}
	upstream, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := step.turn.runtime.streamModel(upstream, step.turn.row, step.turn.directory(), selected, request)
	if err != nil {
		return err
	}
	finish, rawFinish := "", ""
	finished := false
	var usage *llm.TokenUsage
	for event := range stream {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch event.Type {
		case llm.EventTextDelta:
			if err := step.delta(ctx, "text", event.Text, ""); err != nil {
				return err
			}
		case llm.EventReasoningDelta:
			field, _ := event.ProviderMetadata["reasoningField"].(string)
			if err := step.delta(ctx, "reasoning", event.Text, field); err != nil {
				return err
			}
		case llm.EventTextEnd, llm.EventReasoningEnd:
			if err := step.endSpan(ctx); err != nil {
				return err
			}
		case llm.EventStepFinish:
			finish, rawFinish, usage, finished = event.Reason, event.RawReason, event.Usage, true
		case llm.EventProviderError:
			return llm.ProviderFailure(event)
		case llm.EventToolInputStart, llm.EventToolInputDelta, llm.EventToolInputEnd, llm.EventToolCall:
			if step.turn.runtime.tools == nil {
				return promptFault{Type: "unknown", Message: "This V2 turn received an unavailable tool call"}
			}
			if err := step.toolEvent(ctx, event); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !finished {
		return promptFault{Type: "api", Message: "Provider stream ended before completion"}
	}
	if err := step.endSpan(ctx); err != nil {
		return err
	}
	if err := step.markStreamed(ctx); err != nil {
		return err
	}
	switch err := step.runTools(ctx, selected.Agent, finish); {
	case errors.Is(err, locationInteractionCancelled):
		fault := promptFailure(context.Canceled)
		step.assistant.Error = &fault
		finish = "error"
	case err != nil:
		return err
	}
	return step.complete(ctx, selected, finish, rawFinish, usage)
}

func (step *promptStep) firstToken(ctx context.Context) error {
	if err := step.start(ctx); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if step.assistant.Time.FirstToken == nil {
		step.assistant.Time.FirstToken = &now
		if err := step.project(ctx, "session.step.first-token", now, nil); err != nil {
			step.assistant.Time.FirstToken = nil
			return err
		}
	}
	return nil
}

func (step *promptStep) delta(ctx context.Context, kind, text, reasoningField string) error {
	if err := step.firstToken(ctx); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if step.open != nil && step.assistant.Content[step.open.index].Type != kind {
		if err := step.endSpan(ctx); err != nil {
			return err
		}
	}
	if step.open == nil {
		span := assistantSpan{Type: kind, Text: new("")}
		if kind == "reasoning" {
			span.Time = &assistantSpanTime{Created: now}
			if reasoningField != "" {
				span.Native = &reasoningNative{Field: reasoningField}
			}
		}
		step.open = &openPromptSpan{index: len(step.assistant.Content)}
		step.assistant.Content = append(step.assistant.Content, span)
		if err := step.project(ctx, "session."+kind+".started", now, map[string]any{"ordinal": step.open.index}); err != nil {
			step.assistant.Content = step.assistant.Content[:step.open.index]
			step.open = nil
			return err
		}
	}
	return step.turn.emitDelta(step.assistant.ID, step.open.index, kind, text)
}

func (step *promptStep) endSpan(ctx context.Context) error {
	if step.open == nil {
		return nil
	}
	now := time.Now().UnixMilli()
	index := step.open.index
	span := &step.assistant.Content[index]
	previousText := span.Text
	live := step.turn.runtime.liveText(step.turn.row.ID)
	if live.messageID == step.assistant.ID && live.index == index {
		span.Text = &live.text
	}
	if span.Time != nil {
		span.Time.Completed = &now
	}
	fields := map[string]any{"ordinal": index, "text": span.Text}
	if span.Native != nil {
		fields["native"] = span.Native
	}
	if err := step.project(ctx, "session."+span.Type+".ended", now, fields); err != nil {
		span.Text = previousText
		if span.Time != nil {
			span.Time.Completed = nil
		}
		return err
	}
	step.open = nil
	return nil
}

func (step *promptStep) complete(ctx context.Context, selected v2provider.Selection, finish, rawFinish string, usage *llm.TokenUsage) error {
	now := time.Now().UnixMilli()
	step.assistant.Time.Completed = &now
	step.assistant.RawFinish = rawFinish
	switch finish {
	case "stop", "length", "tool-calls", "content-filter", "error":
		step.assistant.Finish = finish
	default:
		step.assistant.Finish = "unknown"
	}
	fields := map[string]any{"assistantMessageID": step.assistant.ID, "tokens": session.Tokens{}, "cost": 0}
	kind := "session.step.ended"
	if step.assistant.Error == nil {
		fields["finish"] = step.assistant.Finish
	} else {
		kind = "session.step.failed"
		fields["error"] = step.assistant.Error
	}
	if rawFinish != "" {
		fields["rawFinish"] = rawFinish
	}
	var change session.V2TurnChange
	if usage != nil {
		tokens := message.TokenCounts{Input: usage.Input, Output: usage.Output, Reasoning: usage.Reasoning}
		tokens.Cache.Read, tokens.Cache.Write = usage.CacheRead, usage.CacheWrite
		cost := catalog.ModelCost(selected.Model, tokens)
		step.assistant.Tokens = &session.Tokens{
			Input: usage.Input, Output: usage.Output, Reasoning: usage.Reasoning,
			Cache: session.Cache{Read: usage.CacheRead, Write: usage.CacheWrite},
		}
		step.assistant.Cost = &cost
		change.Tokens, change.Cost = step.assistant.Tokens, cost
		fields["tokens"], fields["cost"] = step.assistant.Tokens, cost
	}
	step.captureEnd(ctx, fields)
	record, err := json.Marshal(step.assistant)
	if err != nil {
		return err
	}
	change.Update = record
	if err := step.turn.commit(ctx, kind, step.turn.directory(), now, fields, change); err != nil {
		return err
	}
	if usage != nil {
		step.turn.runtime.writer.publishSessionUsage(ctx, step.turn.row.ID)
	}
	return nil
}

func (step *promptStep) markStreamed(ctx context.Context) error {
	if err := step.start(ctx); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	step.assistant.Time.Streamed = &now
	if err := step.project(ctx, "session.step.streamed", now, nil); err != nil {
		step.assistant.Time.Streamed = nil
		return err
	}
	return nil
}

func (step *promptStep) flushAndFail(ctx context.Context, cause error) error {
	if err := step.start(ctx); err != nil {
		return err
	}
	if err := step.endSpan(ctx); err != nil {
		return err
	}
	if step.assistant.Time.FirstToken != nil && step.assistant.Time.Streamed == nil {
		if err := step.markStreamed(ctx); err != nil {
			return err
		}
	}
	if err := step.failUnfinishedTools(ctx, cause); err != nil {
		return err
	}
	return step.fail(ctx, cause)
}

func (step *promptStep) fail(ctx context.Context, cause error) error {
	now := time.Now().UnixMilli()
	fault := promptFailure(cause)
	step.assistant.Time.Completed = &now
	step.assistant.Finish, step.assistant.Error = "error", &fault
	fields := map[string]any{"error": fault}
	step.captureEnd(ctx, fields)
	return step.project(ctx, "session.step.failed", now, fields)
}

func (step *promptStep) project(ctx context.Context, kind string, now int64, fields map[string]any) error {
	if fields == nil {
		fields = make(map[string]any, 1)
	}
	fields["assistantMessageID"] = step.assistant.ID
	record, err := json.Marshal(step.assistant)
	if err != nil {
		return err
	}
	version := 1
	if kind == "session.tool.success" || kind == "session.tool.failed" {
		version = 2
	}
	return step.turn.commitVersion(ctx, kind, version, step.turn.directory(), now, fields, session.V2TurnChange{Update: record})
}

func (turn promptExecution) recoverUnfinished(ctx context.Context, cause error) error {
	entries, err := turn.runtime.history.List(ctx, turn.row.ID, transcript.Filter{Type: "assistant", Order: "asc"})
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Legacy != nil {
			continue
		}
		var record assistantTurnRecord
		if err := json.Unmarshal(entry.Native, &record); err != nil {
			return err
		}
		if record.Time.Completed == nil {
			step := promptStep{turn: turn, assistant: record}
			if err := step.failUnfinishedTools(ctx, cause); err != nil {
				return err
			}
			if err := step.fail(ctx, context.Canceled); err != nil {
				return err
			}
		}
	}
	return nil
}

func modelMessages(history transcript.ContextWindow, selected v2provider.Selection, batchSize int, settledOnly bool) ([]llm.ModelMessage, error) {
	messages := make([]llm.ModelMessage, 0, len(history.Entries))
	_, chatCompletions := selected.Provider.(*openai.Client)
	var capability llm.Capability
	if selected.Provider != nil {
		capability = selected.Provider.Capability()
	}
	synthetic := make(map[int]bool)
	lastInput := -1
	for index, entry := range history.Entries {
		if entry.Type == "compaction" {
			if index == 0 && history.Native != nil {
				messages = append(messages, history.Native...)
				continue
			}
			var kept []transcript.Entry
			if index == 0 {
				kept = history.Kept
			}
			message, err := checkpointModelMessage(entry.Native, kept)
			if err != nil {
				return nil, err
			}
			if message != nil {
				message.SourceID = entry.ID
				messages = append(messages, *message)
			}
			continue
		}
		var record struct {
			Text     string          `json:"text"`
			Content  []assistantSpan `json:"content"`
			Error    *promptFault    `json:"error"`
			Model    writeModel      `json:"model"`
			Metadata json.RawMessage `json:"metadata"`
			Location sessionLocation `json:"location"`
			Time     struct {
				Completed json.RawMessage `json:"completed"`
			} `json:"time"`
			Files  []promptFile `json:"files"`
			Skills []struct {
				Text string `json:"text"`
			} `json:"skills"`
		}
		switch entry.Type {
		case "user", "assistant", "synthetic", "system", "skill", "location-switched":
		default:
			continue
		}
		native := entry.Native
		if entry.Legacy != nil {
			var err error
			native, err = transcript.ProjectLegacy(*entry.Legacy, entry.LegacyPartTimes)
			if err != nil {
				return nil, err
			}
		}
		if err := json.Unmarshal(native, &record); err != nil {
			return nil, fmt.Errorf("decode prompt history: %w", err)
		}
		if settledOnly && entry.Type == "assistant" && (len(record.Time.Completed) == 0 || string(record.Time.Completed) == "null") {
			break
		}
		msg := llm.ModelMessage{Role: llm.RoleUser}
		switch entry.Type {
		case "location-switched":
			msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentText,
				Text: workingDirectoryNotice(record.Location.Directory)})
		case "system":
			var metadata struct {
				Notice string `json:"notice"`
			}
			if json.Unmarshal(record.Metadata, &metadata) == nil && metadata.Notice == "instructions" {
				msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentText, Text: instructionSystemUpdate(record.Text)})
			} else {
				msg = textMessage(llm.RoleSystem, record.Text)
			}
		case "synthetic":
			synthetic[len(messages)] = true
			msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentText, Text: record.Text})
		case "skill":
			msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentText, Text: record.Text})
		case "user":
			for _, skill := range record.Skills {
				if skill.Text != "" {
					msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentText, Text: skill.Text})
				}
			}
			msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentText, Text: record.Text})
			for _, file := range record.Files {
				part, err := file.modelPart()
				if err != nil {
					return nil, err
				}
				msg.Content = append(msg.Content, part)
			}
		case "assistant":
			if record.Error == nil || record.Error.Type == "aborted" {
				replayReasoning := chatCompletions && record.Model.ProviderID == selected.ProviderID
				for _, assistant := range assistantModelMessages(record.Content, replayReasoning, capability) {
					assistant.SourceID = entry.ID
					messages = append(messages, assistant)
				}
			}
			continue
		}
		if len(msg.Content) > 0 {
			msg.SourceID = entry.ID
			if entry.Type != "system" && entry.Type != "location-switched" {
				lastInput = len(messages)
			}
			messages = append(messages, msg)
		}
	}
	if batchSize > 1 {
		messages = combineSteeringBatch(messages, lastInput, batchSize, synthetic)
	}
	return messages, nil
}
