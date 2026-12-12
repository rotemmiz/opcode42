package transcript

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// DecodeError identifies a stored record that cannot be read.
type DecodeError struct {
	MessageID string
	Err       error
}

func (err *DecodeError) Error() string {
	return fmt.Sprintf("decode transcript record %q: %v", err.MessageID, err.Err)
}

func (err *DecodeError) Unwrap() error { return err.Err }

// ContextWindow includes the active window and the earlier records a summary
// keeps as recent text. A nil Kept slice means the checkpoint has no reference.
type ContextWindow struct {
	Entries []Entry
	Kept    []Entry
}

// Context reads the model-neutral window at the latest completed compaction.
func (s *Store) Context(ctx context.Context, sessionID string) (ContextWindow, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ContextWindow{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var checkpoint int64
	var keepID string
	err = tx.QueryRowContext(ctx, `WITH latest AS (
		SELECT sequence, json_extract(native, '$.metadata.keepID') AS keep_id FROM session_transcript
		WHERE session_id = ?1 AND type = 'compaction' AND json_extract(native, '$.status') = 'completed'
		ORDER BY sequence DESC LIMIT 1
	) SELECT COALESCE(latest.sequence, 0), COALESCE(latest.keep_id, '')
	FROM session LEFT JOIN latest ON TRUE WHERE session.id = ?1`, sessionID).Scan(&checkpoint, &keepID)
	if errors.Is(err, sql.ErrNoRows) {
		return ContextWindow{}, ErrSessionNotFound
	}
	if err != nil {
		return ContextWindow{}, err
	}
	entries, err := ListInTx(ctx, tx, sessionID, Filter{Order: "asc", fromSequence: checkpoint, retireInstructions: true})
	if err != nil {
		return ContextWindow{}, err
	}
	window := ContextWindow{Entries: entries}
	if strings.HasPrefix(keepID, "msg_") {
		var first int64
		err := tx.QueryRowContext(ctx, `SELECT sequence FROM session_transcript WHERE session_id = ? AND id = ?`, sessionID, keepID).Scan(&first)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ContextWindow{}, err
		}
		if err == nil {
			window.Kept, err = ListInTx(ctx, tx, sessionID, Filter{Order: "asc", fromSequence: first, beforeSequence: checkpoint})
			if err != nil {
				return ContextWindow{}, err
			}
		}
	}
	return window, tx.Commit()
}
