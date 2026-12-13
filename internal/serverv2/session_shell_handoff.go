package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

var errShellHandoff = errors.New("shell tool handed to the replacement listener")

type shellHandoffStep struct {
	step   promptStep
	span   int
	note   *session.InboxItem
	resume bool
}

// shellHandoff finds the exact unfinished call by its durable assistant and
// call IDs. The same call ID can appear in more than one model response.
func (runtime *promptRuntime) shellHandoff(ctx context.Context, row session.ReadRow, shell v2shell.RecoveredToolShell) (*shellHandoffStep, error) {
	owner := shell.Owner
	if owner.AssistantID == "" || owner.CallID == "" || owner.RestartID == "" {
		return nil, nil
	}
	entries, err := runtime.history.List(ctx, row.ID, transcript.Filter{Type: "assistant", MessageID: owner.AssistantID})
	if err != nil || len(entries) == 0 || entries[0].Legacy != nil {
		return nil, err
	}
	var record assistantTurnRecord
	if err := json.Unmarshal(entries[0].Native, &record); err != nil {
		return nil, err
	}
	for i, span := range record.Content {
		if span.Type == "tool" && span.Name == "shell" && span.ID == owner.CallID && span.State != nil {
			return runtime.handoffForSpan(ctx, row, shell, record, i)
		}
	}
	return nil, nil
}

func (runtime *promptRuntime) handoffForSpan(ctx context.Context, row session.ReadRow, shell v2shell.RecoveredToolShell,
	record assistantTurnRecord, index int,
) (*shellHandoffStep, error) {
	state := record.Content[index].State
	unsettled := state.Status == "running" && record.Time.Completed == nil
	alreadyMoved := state.Status == "completed" && state.Metadata != nil &&
		(*state.Metadata)["shellID"] == shell.Process.Info().ID && (*state.Metadata)["status"] == "running"
	if !unsettled && !alreadyMoved {
		return nil, nil
	}
	// Ordinary background completions have no restart receipt. A replacement
	// can also be interrupted between admitting the note and settling the call.
	note := session.InboxItem{ID: shell.Owner.RestartID, SessionID: row.ID, Type: "synthetic", Delivery: inboxSteer}
	_, pending, found, err := runtime.writer.sessions.FindInboxReceiptV2(ctx, note)
	if err != nil || (!unsettled && !found) {
		return nil, err
	}
	handoff := &shellHandoffStep{
		step: promptStep{turn: promptExecution{runtime: runtime, row: row}, assistant: record},
		span: index, resume: pending,
	}
	if !found {
		note.Time.Created = time.Now().UnixMilli()
		note.Payload = json.RawMessage(`{"text":"The server restarted while you were working. Continue from where you left off without repeating completed work.","description":"Continuing after restart","metadata":{"notice":"restart"}}`)
		handoff.note, handoff.resume = &note, true
	}
	return handoff, nil
}

func (handoff *shellHandoffStep) settle(ctx context.Context, info v2shell.Info) error {
	step := &handoff.step
	span := &step.assistant.Content[handoff.span]
	if span.State.Status == "running" {
		content, metadata, err := backgroundShellResult(info, 0)
		if err != nil {
			return err
		}
		if span.Time == nil {
			span.Time = &assistantSpanTime{Created: info.Time.Started}
		}
		if err := step.completeTool(ctx, span, content, metadata); err != nil {
			return err
		}
	}
	if step.assistant.Time.Completed != nil {
		return nil
	}
	if err := step.failUnfinishedTools(ctx, context.Canceled); err != nil {
		return err
	}
	return step.fail(ctx, context.Canceled)
}
