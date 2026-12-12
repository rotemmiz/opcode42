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
	Messages     []transcript.Entry
	Instructions string
	Update       string
}

// PreviewV2Model reads history and pending instruction changes in one snapshot.
func (s *Store) PreviewV2Model(ctx context.Context, sessionID, environment string) (V2ModelPreview, error) {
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
	update, err := diffV2Instructions(entries, observed, environment)
	if err != nil {
		return V2ModelPreview{}, err
	}
	if initial {
		baseline.Text = baselineV2Instructions(observed)
		update.Text = ""
	}
	messages, err := transcript.ListInTx(ctx, tx, sessionID, transcript.Filter{
		Order: "asc", MinSystemSequence: baseline.Sequence,
	})
	if err != nil {
		return V2ModelPreview{}, err
	}
	return V2ModelPreview{Messages: messages, Instructions: baseline.Text, Update: update.Text}, tx.Commit()
}
