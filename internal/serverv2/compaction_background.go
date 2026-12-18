package serverv2

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

const (
	backgroundCompactionLead = 60_000
	backgroundCacheLifetime  = 5 * time.Minute
	backgroundCacheMargin    = 30 * time.Second
	backgroundMaxFailures    = 2
)

// A prepared summary is local to the daemon. The worker records its usage
// immediately, then exposes its result to a foreground compaction via done.
type backgroundSummary struct {
	firstID   string
	keepID    string
	tailLimit int
	failures  int
	cancel    context.CancelFunc
	done      chan struct{}
	work      compactionRecord
	err       error
}

func backgroundCompactionEnabled(selected v2provider.Selection) bool {
	if selected.NativeCompaction || !automaticCompactionEnabled(selected) {
		return false
	}
	enabled, explicit := selected.Compaction["background"].(bool)
	return (!explicit || enabled) && (selected.Model.Limit.Context > 0 || selected.Model.Limit.Input > 0)
}

func backgroundThreshold(ceiling int, firstInput float64) float64 {
	return float64(ceiling) - min(backgroundCompactionLead, (float64(ceiling)-firstInput)/2)
}

func (step *promptStep) precomputeAfterStep(ctx context.Context, selected v2provider.Selection, request *llm.Request) {
	record := step.assistant
	if !backgroundCompactionEnabled(selected) || record.Tokens == nil || record.Error != nil || ctx.Err() != nil {
		return
	}
	ceiling, _ := compactionBudget(selected.Model.Limit, selected.Compaction["buffer"])
	usage := *record.Tokens
	if promptTokenTotal(usage)+usage.Output+usage.Reasoning < backgroundThreshold(ceiling, 0) && len(step.toolCalls) == 0 {
		return
	}
	turn := step.turn
	window, err := turn.runtime.history.Context(ctx, turn.row.ID, modelContextBoundary(selected))
	if err != nil {
		return
	}
	messages, err := modelMessages(window, selected, 1, true)
	if err == nil {
		settled := *request
		settled.Messages = messages
		turn.precomputeSummary(ctx, selected, window, &settled)
	}
}

func (turn promptExecution) precomputeSummary(ctx context.Context, selected v2provider.Selection,
	window transcript.ContextWindow, request *llm.Request) {
	if !backgroundCompactionEnabled(selected) || ctx.Err() != nil {
		return
	}
	ceiling, _ := compactionBudget(selected.Model.Limit, selected.Compaction["buffer"])
	size, _ := measuredCompactionPrompt(window, selected, request.Messages)
	if float64(size) < backgroundThreshold(ceiling, 0) {
		return
	}
	var anchor promptMeasurement
	anchorIndex := -1
	for i := len(window.Entries) - 1; i > 0; i-- {
		if measurement, ok := readPromptMeasurement(window.Entries[i], selected.ProviderID); ok {
			anchor, anchorIndex = measurement, i
			break
		}
	}
	if anchorIndex < 0 || anchor.Model.ID != selected.ModelID ||
		time.Since(time.UnixMilli(anchor.Time.Created)) > compactionCacheTTL(selected.CacheTTL)-backgroundCacheMargin {
		return
	}
	var variant string
	if anchor.Model.Variant != nil {
		variant = *anchor.Model.Variant
	}
	if variant != selected.Variant {
		return
	}
	for _, entry := range window.Entries[:anchorIndex+1] {
		if first, ok := readPromptMeasurement(entry, selected.ProviderID); ok {
			if float64(size) < backgroundThreshold(ceiling, promptTokenTotal(*first.Tokens)) {
				return
			}
			break
		}
	}

	runtime := turn.runtime
	sid := turn.row.ID
	runtime.mu.Lock()
	existing := runtime.summaries[sid]
	runtime.mu.Unlock()
	anchorID := window.Entries[anchorIndex].ID
	failures := 0
	if existing != nil {
		failures = existing.failures
		failed := false
		select {
		case <-existing.done:
			failed = existing.err != nil
		default:
		}
		if failed {
			failures++
		}
		if start := existing.start(window); start >= 0 {
			if existing.keepID == anchorID || failures >= backgroundMaxFailures ||
				!failed && backgroundTailFits(window.Entries[start:], existing.tailLimit) {
				return
			}
		}
	}

	plan, err := turn.planCompaction(ctx, selected)
	if err != nil {
		slog.WarnContext(ctx, "cannot prepare background compaction", "session", sid, "error", err)
		return
	}
	budget, _ := compactionBudget(plan.model.Model.Limit, plan.buffer)
	job := &backgroundSummary{firstID: window.Entries[0].ID, keepID: anchorID,
		tailLimit: budget * 40 / 100, failures: failures, done: make(chan struct{})}
	window.Entries = window.Entries[:anchorIndex]
	preview := session.V2ModelPreview{Window: window, Instructions: turn.instructionBaseline.Text}
	primary := llm.Request{SystemPrompts: request.SystemPrompts, Tools: request.Tools}
	runtime.startBackgroundSummary(ctx, turn, existing, job, plan, preview, primary)
}

func (runtime *promptRuntime) startBackgroundSummary(active context.Context, turn promptExecution, existing, job *backgroundSummary,
	plan compactionPlan, preview session.V2ModelPreview, primary llm.Request) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	sid := turn.row.ID
	if active.Err() != nil || runtime.parent.Err() != nil || runtime.runs[sid] != turn.runState || runtime.summaries[sid] != existing {
		return
	}
	if existing != nil {
		existing.cancel()
	}
	ctx, cancel := context.WithCancel(runtime.parent)
	job.cancel = cancel
	runtime.summaries[sid] = job
	runtime.workers[job.done] = struct{}{}
	go func() {
		defer func() {
			cancel()
			runtime.mu.Lock()
			delete(runtime.workers, job.done)
			close(job.done)
			runtime.mu.Unlock()
		}()
		job.err = turn.compactWindow(ctx, &job.work, plan, preview, 0, &primary)
		if job.err != nil && !errors.Is(job.err, context.Canceled) && !errors.Is(job.err, session.ErrNotFound) {
			slog.WarnContext(ctx, "V2 background compaction failed", "session", sid, "keep", job.keepID, "error", job.err)
		}
	}()
}

func (runtime *promptRuntime) takeBackgroundSummary(sessionID string) *backgroundSummary {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	summary := runtime.summaries[sessionID]
	delete(runtime.summaries, sessionID)
	return summary
}

func (held *backgroundSummary) start(window transcript.ContextWindow) int {
	if len(window.Entries) == 0 || window.Entries[0].ID != held.firstID {
		return -1
	}
	return slices.IndexFunc(window.Entries, func(entry transcript.Entry) bool { return entry.ID == held.keepID })
}

func (held *backgroundSummary) apply(ctx context.Context, work *compactionRecord,
	plan compactionPlan, window transcript.ContextWindow, overflowInput int) (bool, error) {
	budget, _ := compactionBudget(plan.model.Model.Limit, plan.buffer)
	if overflowInput > 0 {
		budget = min(budget, overflowInput*85/100)
	}
	start := held.start(window)
	if start < 0 || !backgroundTailFits(window.Entries[start:], budget*40/100) {
		return false, nil
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-held.done:
	}
	if held.err != nil {
		return false, nil
	}
	work.Summary, work.Tokens, work.Cost = held.work.Summary, held.work.Tokens, held.work.Cost
	work.Native = held.work.Native
	work.Metadata = map[string]any{"keepID": held.keepID}
	maps.Copy(work.Metadata, held.work.Metadata)
	work.Model = held.work.Model
	return true, nil
}

func backgroundTailFits(entries []transcript.Entry, budget int) bool {
	chars := 0
	for _, entry := range entries {
		raw, err := projectHistoryEntry(entry, livePromptText{})
		if err != nil {
			return false
		}
		text, err := recentMessageText(raw)
		if err != nil {
			return false
		}
		if text == "" {
			continue
		}
		if chars != 0 {
			chars += 2
		}
		chars += utf16Length(text)
		if (chars+2)/4 > budget {
			return false
		}
	}
	return true
}

func compactionCacheTTL(text string) time.Duration {
	if days, ok := strings.CutSuffix(text, "d"); ok {
		const day = 24 * time.Hour
		if number, err := strconv.ParseInt(days, 10, 64); err == nil && number > 0 && number <= int64(math.MaxInt64/day) {
			return time.Duration(number) * day
		}
	}
	if ttl, err := time.ParseDuration(text); err == nil && ttl > 0 {
		return ttl
	}
	return backgroundCacheLifetime
}
