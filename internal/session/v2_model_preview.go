package session

import (
	"context"
	"database/sql"
	"errors"

	"github.com/rotemmiz/opcode42/internal/transcript"
)

// V2ModelPreview contains the transcript and instructions available to a
// buffered generation without advancing the session's instruction state.
type V2ModelPreview struct {
	Window       transcript.ContextWindow
	Instructions string
	Update       string
}

// PreviewV2Model reads history and pending instruction changes in one snapshot.
func (s *Store) PreviewV2Model(ctx context.Context, sessionID, environment string, references []V2ReferenceInstruction, boundary transcript.ContextBoundary) (V2ModelPreview, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return V2ModelPreview{}, err
	}
	defer func() { _ = tx.Rollback() }()
	entries, err := readV2Instructions(ctx, tx, sessionID, true)
	if err != nil {
		return V2ModelPreview{}, err
	}
	baseline, observed, err := readV2InstructionState(ctx, tx, sessionID)
	initial := errors.Is(err, sql.ErrNoRows)
	if initial {
		observed = make(map[string]v2InstructionValue)
	} else if err != nil {
		return V2ModelPreview{}, err
	}
	update, err := diffV2Instructions(entries, observed, environment, references)
	if err != nil {
		return V2ModelPreview{}, err
	}
	if initial {
		baseline.Text = baselineV2Instructions(observed)
		update.Text = ""
	}
	window, err := transcript.ContextInTx(ctx, tx, sessionID, boundary)
	if err != nil {
		return V2ModelPreview{}, err
	}
	return V2ModelPreview{Window: window, Instructions: baseline.Text, Update: update.Text}, tx.Commit()
}
