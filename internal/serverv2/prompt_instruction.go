package serverv2

import (
	"context"
	"strings"

	"github.com/rotemmiz/opcode42/internal/session"
)

func (turn *promptExecution) observeContinuationInstructions(ctx context.Context) error {
	defer turn.runtime.writer.lockMutations()()
	if !turn.current() {
		return session.ErrNotFound
	}
	return turn.observeInstructions(ctx)
}

// observeInstructions runs under the shared session mutation lock to preserve
// publication order with inbox delivery and the next model step.
func (turn *promptExecution) observeInstructions(ctx context.Context) error {
	writer := turn.runtime.writer
	baseline, update, err := writer.sessions.ObserveV2Instructions(ctx, turn.row.ID)
	if err != nil {
		return err
	}
	turn.instructionBaseline = baseline
	if update == nil {
		return nil
	}
	event := wireEvent{
		ID: update.ID, Created: update.Created, Type: "session.instructions.updated",
		Location: &sessionLocation{Directory: turn.directory()},
		Durable:  &eventSequence{AggregateID: turn.row.ID, Seq: update.Sequence, Version: 2},
		Data: struct {
			SessionID string            `json:"sessionID"`
			Delta     map[string]string `json:"delta"`
			Text      string            `json:"text,omitempty"`
		}{turn.row.ID, update.Delta, update.Text},
	}
	if update.Initial {
		event.Metadata = map[string]any{"instructions": map[string]bool{"initial": true}}
	}
	writer.events.publish(event)
	return nil
}

var escapeInstructionUpdate = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func instructionSystemUpdate(text string) string {
	return "<system-update>\n" + escapeInstructionUpdate.Replace(text) + "\n</system-update>"
}
