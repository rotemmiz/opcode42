package serverv2

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/resource"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

const compactionTemplate = `<template>
## Objective
## Requirements
## Decisions
## Work State
### Completed
### Active
### Blocked
## Next Move
## Relevant Files
## Important Context
</template>`

const compactionInstructions = `
Return a concise Markdown handoff for another agent to resume the user's work. Use the applicable headings below and omit the template tags. Record the goal, user constraints, decisions and reasons, completed and pending work, blockers, and next actions. Keep exact paths, commands, identifiers, errors, and review or deployment state when needed. Carry unresolved requests forward in the user's own words. Include only files needed to continue.

Summarize what the user and assistant said and did. The next agent receives current instructions and environment details separately. Return only the handoff. Do not execute tasks or call tools.

` + compactionTemplate

const compactionReminder = "Return only the summary using the exact headings from the template. Do not call tools."

func (turn *promptExecution) compactBeforeStep(ctx context.Context, selected v2provider.Selection, overflowInput int) (*promptFault, error) {
	work, err := turn.startAutomaticCompaction(ctx)
	if err != nil {
		return nil, err
	}
	fault, err := turn.executeCompaction(ctx, work, &selected, overflowInput)
	if err != nil || fault != nil {
		return fault, err
	}
	return nil, turn.observeContinuationInstructions(ctx)
}

func (turn promptExecution) executeCompaction(ctx context.Context, work compactionRecord, primary *v2provider.Selection, overflowInput int) (*promptFault, error) {
	if err := turn.summarize(ctx, &work, primary, overflowInput); err != nil {
		work.Error = new(promptFailure(err))
	}
	if ctx.Err() != nil {
		work.Error = &promptFault{Type: "aborted", Message: "Compaction cancelled"}
		if work.Reason == "auto" {
			work.Error = &promptFault{Type: "compaction.interrupted", Message: "Compaction was interrupted"}
		}
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := turn.completeCompaction(settleCtx, work, false); err != nil {
		return nil, err
	}
	return work.Error, ctx.Err()
}

func (turn promptExecution) summarize(ctx context.Context, work *compactionRecord, primary *v2provider.Selection, overflowInput int) error {
	runtime := turn.runtime
	held := runtime.takeBackgroundSummary(turn.row.ID)
	if held != nil {
		defer held.cancel()
	}
	var selected v2provider.Selection
	if primary != nil {
		selected = *primary
	} else {
		row, err := runtime.writer.sessions.GetV2(ctx, turn.row.ID)
		if err != nil {
			return err
		}
		selected, err = runtime.resolveSessionModel(ctx, row, turn.directory(), "compaction")
		if err != nil {
			return err
		}
	}
	plan, err := turn.planCompaction(ctx, selected)
	if err != nil {
		return err
	}
	if held != nil && plan.native {
		held.cancel()
		held = nil
	}
	preview, err := runtime.writer.sessions.PreviewV2Model(ctx, turn.row.ID,
		runtime.instructionEnvironment(ctx, turn.row, turn.directory()), modelContextBoundary(plan.model))
	if err != nil {
		return err
	}
	if held != nil {
		if applied, err := held.apply(ctx, work, plan, preview.Window, overflowInput); applied || err != nil {
			return err
		}
		held.cancel()
	}
	return turn.compactWindow(ctx, work, plan, preview, overflowInput, nil)
}

type compactionPlan struct {
	model  v2provider.Selection
	native bool
	keep   int
	buffer any
}

func (turn promptExecution) planCompaction(ctx context.Context, selected v2provider.Selection) (compactionPlan, error) {
	cfg, err := config.LoadV2(turn.directory())
	if err != nil {
		return compactionPlan{}, err
	}
	keep := 15000
	settings, _ := cfg["compaction"].(map[string]any)
	retention, _ := settings["keep"].(map[string]any)
	if configured, ok := retention["tokens"].(float64); ok && configured >= 0 {
		keep = int(configured)
	}
	useNative := selected.NativeCompaction
	if !useNative {
		agent := resource.Agent{Name: "compaction"}
		if alternate := v2provider.AgentModel(agent, v2provider.AgentSettings(cfg, agent.Name)); alternate != nil {
			model := session.V2ModelRef{ProviderID: alternate["providerID"], ID: alternate["id"]}
			if variant := alternate["variant"]; variant != "" {
				model.Variant = &variant
			}
			override, err := turn.runtime.resolveModelRequest(ctx, turn.directory(), selected.Agent, modelResolveEvent{
				SessionID: turn.row.ID, Agent: agent.Name, Kind: "compaction", Model: model,
			})
			if err == nil {
				selected = override
			}
		}
	}
	return compactionPlan{model: selected, native: useNative, keep: keep, buffer: settings["buffer"]}, nil
}

func (turn promptExecution) compactWindow(ctx context.Context, work *compactionRecord, plan compactionPlan,
	preview session.V2ModelPreview, overflowInput int, primary *llm.Request) error {
	selected := plan.model
	previous, err := previousCompaction(preview.Window)
	if err != nil {
		return err
	}
	keepID, err := compactionTail(preview.Window, previous, plan.keep)
	if err != nil {
		return err
	}
	messages, err := modelMessages(preview.Window, 1, true)
	if err != nil {
		return err
	}
	prompt := compactionInstructions
	if previous != nil {
		prompt = "Update the prior checkpoint into a single handoff. Preserve still-relevant facts and unresolved work, and reconcile them with the newer conversation.\n" + prompt
	}
	request := llm.Request{
		Model: selected.WireModelID, Messages: messages,
		SystemPrompts: slices.Clone(selected.SystemPrompts),
		Temperature:   selected.Temperature, TopP: selected.TopP, MaxOutputTokens: summaryOutputLimit(selected.Model.Limit.Output),
	}
	if preview.Instructions != "" {
		request.SystemPrompts = append(request.SystemPrompts, preview.Instructions)
	}
	if primary != nil {
		// The held summary covers the whole cached prefix. Its tail is
		// chosen when the finished checkpoint is installed.
		keepID = ""
		request.SystemPrompts, request.Tools = primary.SystemPrompts, primary.Tools
	} else if plan.native {
		request.MaxOutputTokens = selected.Model.Limit.Output
		request.Tools, err = turn.compactionTools(ctx, selected)
		if err != nil {
			return err
		}
	}
	hooks, err := turn.runtime.plugins.sessionHooks(ctx, turn.directory())
	if err != nil {
		return err
	}
	result, err := turn.applyCompactionHooks(ctx, hooks, selected, &request, preview.Window, plan.buffer)
	if err != nil {
		return err
	}
	if err := turn.runtime.applyModelRequestHook(ctx, hooks, turn.row, "compaction", selected, &request); err != nil {
		return err
	}
	if result != nil {
		work.Model = selectionModelRef(selected)
		work.Summary, work.Native, work.Metadata = &result.Summary, result.Native, result.Metadata
		if !plan.native && keepID != "" {
			if work.Metadata == nil {
				work.Metadata = make(map[string]any, 1)
			}
			if _, chosen := work.Metadata["keepID"]; !chosen {
				work.Metadata["keepID"] = keepID
			}
		}
		if tokens := result.Tokens; tokens != nil {
			return turn.recordCompactionUsage(ctx, work, selected, llm.TokenUsage{Input: tokens.Input,
				Output: tokens.Output, Reasoning: tokens.Reasoning, CacheRead: tokens.Cache.Read, CacheWrite: tokens.Cache.Write})
		}
		return nil
	}
	text := ""
	if plan.native {
		if err := turn.writeNativeCheckpoint(ctx, work, selected, request, preview.Window, plan.keep, plan.buffer, overflowInput); err != nil {
			return err
		}
	} else {
		var delta func(string) error
		if primary == nil {
			delta = turn.emitCompactionDelta
		}
		text, err = turn.summarizeWindow(ctx, work, selected, request, preview.Window, keepID, prompt, plan.buffer, overflowInput, delta)
		if err != nil {
			return err
		}
		if keepID != "" {
			work.Metadata = map[string]any{"keepID": keepID}
		}
	}
	work.Model = selectionModelRef(selected)
	work.Summary = &text
	return nil
}

func summaryOutputLimit(output int) int {
	if output <= 0 {
		return 32000
	}
	return min(output, 256000)
}

func selectionModelRef(selected v2provider.Selection) *writeModel {
	model := &writeModel{ID: selected.ModelID, ProviderID: selected.ProviderID}
	if selected.Variant != "" {
		model.Variant = &selected.Variant
	}
	return model
}

func (turn promptExecution) emitCompactionDelta(text string) error {
	writer := turn.runtime.writer
	defer writer.lockMutations()()
	if !turn.current() {
		return session.ErrNotFound
	}
	writer.events.publishVolatile("session.compaction.delta", turn.directory(),
		map[string]string{"sessionID": turn.row.ID, "text": text})
	return nil
}

func (turn promptExecution) requestSummary(ctx context.Context, work *compactionRecord, selected v2provider.Selection,
	request llm.Request, input int, prompt string, onDelta func(string) error) (string, error) {
	request.Messages = append(slices.Clip(request.Messages), textMessage(llm.RoleUser, prompt))
	input += compactionTokens(prompt)
	limit := selected.Model.Limit
	requested := request.MaxOutputTokens
	for attempt := 0; attempt < 2; attempt++ {
		if requested > 0 && limit.Context > 0 {
			room := max(1024, limit.Context-input)
			estimatedRoom := max(1024, limit.Context-int(math.Ceil(float64(input)*1.15)))
			request.MaxOutputTokens = min(requested, max(estimatedRoom, min(32000, room)))
		}
		done, err := generateWithRetry(ctx, selected.Provider, &request, onDelta)
		if err != nil {
			return "", err
		}
		if done.HasUsage {
			if err := turn.recordCompactionUsage(ctx, work, selected, done.Usage); err != nil {
				return "", err
			}
		}
		switch done.Reason {
		case "length":
			return "", promptFault{Type: "compaction.failed", Message: "Compaction summary reached the output token limit"}
		case "content-filter":
			return "", promptFault{Type: "provider.content-filter", Message: "Compaction summary was blocked by the provider"}
		case "error":
			return "", promptFault{Type: "compaction.failed", Message: "Compaction generation failed"}
		}
		if filledSummary(done.Text) {
			return done.Text, nil
		}
		if attempt == 0 {
			request.Messages = append(request.Messages, textMessage(llm.RoleUser, compactionReminder))
			input += compactionTokens(compactionReminder)
		} else if strings.TrimSpace(done.Text) == "" {
			return "", promptFault{Type: "compaction.failed", Message: "Compaction produced no summary"}
		}
	}
	return "", promptFault{Type: "compaction.failed", Message: "Compaction summary did not match the required template"}
}

func (turn promptExecution) recordCompactionUsage(ctx context.Context, work *compactionRecord,
	selected v2provider.Selection, usage llm.TokenUsage) error {
	result := bufferedResult(selected.Model, llm.Completion{Usage: usage})
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := turn.runtime.recordGenerationUsage(commitCtx, turn.row, result); err != nil {
		return err
	}
	work.addUsage(result)
	return nil
}

func (work *compactionRecord) addUsage(result generatedSessionText) {
	if work.Tokens == nil {
		work.Tokens, work.Cost = &result.Tokens, &result.Cost
		return
	}
	work.Tokens.Input += result.Tokens.Input
	work.Tokens.Output += result.Tokens.Output
	work.Tokens.Reasoning += result.Tokens.Reasoning
	work.Tokens.Cache.Read += result.Tokens.Cache.Read
	work.Tokens.Cache.Write += result.Tokens.Cache.Write
	*work.Cost += result.Cost
}

func filledSummary(text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "##") && strings.Contains(compactionTemplate, "\n"+line+"\n") {
			return true
		}
	}
	return false
}

func previousCompaction(window transcript.ContextWindow) (*compactionRecord, error) {
	if len(window.Entries) == 0 || window.Entries[0].Type != "compaction" {
		return nil, nil
	}
	var record compactionRecord
	if err := json.Unmarshal(window.Entries[0].Native, &record); err != nil {
		return nil, err
	}
	if record.Status != "completed" {
		return nil, nil
	}
	return &record, nil
}

func compactionTail(window transcript.ContextWindow, previous *compactionRecord, keep int) (string, error) {
	type retainedEntry struct {
		id   string
		size int
	}
	var entries []retainedEntry
	lastUser := -1
	for _, entry := range window.Entries {
		raw, err := projectHistoryEntry(entry, livePromptText{})
		if err != nil {
			return "", err
		}
		text, err := recentMessageText(raw)
		if err != nil {
			return "", err
		}
		if text == "" {
			continue
		}
		if entry.Type == "user" {
			lastUser = len(entries)
		}
		entries = append(entries, retainedEntry{id: entry.ID, size: compactionTokens(text) + 1})
	}
	if len(entries) == 0 {
		return "", promptFault{Type: "compaction.unavailable", Message: "Nothing to compact yet"}
	}
	start := len(entries)
	for start > 0 && entries[start-1].size <= keep {
		start--
		keep -= entries[start].size
	}
	switch {
	case start == len(entries):
		return "", nil
	case start > 0:
		return entries[start].id, nil
	case lastUser > 0:
		return entries[lastUser].id, nil
	case previous != nil:
		recent, _ := previous.Metadata["recent"].(string)
		if window.Kept != nil || recent != "" {
			return entries[0].id, nil
		}
	}
	return "", nil
}
