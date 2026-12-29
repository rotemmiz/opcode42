package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/rotemmiz/opcode42/internal/media"
)

// UpdateNative replaces the JSON for an existing native record without changing
// its transcript position. An update cannot cross sessions or record kinds.
func UpdateNative(ctx context.Context, tx *sql.Tx, sessionID string, record json.RawMessage) error {
	entry, err := decodeNativeRecord(record)
	if err != nil {
		return err
	}
	native, blobs, err := media.SplitSessionPayload(ctx, entry.Native, entry.Type)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE session_transcript SET native = ?
		WHERE id = ? AND session_id = ? AND type = ? AND native IS NOT NULL`,
		string(native), entry.ID, sessionID, entry.Type)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated != 1 {
		return fmt.Errorf("native transcript record %q is not present in session %q", entry.ID, sessionID)
	}
	if entry.Type != "user" && entry.Type != "assistant" {
		return nil
	}
	return media.SaveSessionRefs(ctx, tx, media.SessionOwner{ID: entry.ID}, blobs, true)
}

// OutputLimitExhausted reports whether the latest three model responses all
// reached the output limit without an intervening user message.
func (s *Store) OutputLimitExhausted(ctx context.Context, sessionID string) (bool, error) {
	var exhausted bool
	err := s.db.QueryRowContext(ctx, `SELECT count(*) = 3 FROM (
		SELECT type, json_extract(native, '$.finish') AS finish FROM session_transcript
		WHERE session_id = ? AND type IN ('assistant', 'user')
		ORDER BY sequence DESC LIMIT 3
	) WHERE type = 'assistant' AND finish = 'length'`, sessionID).Scan(&exhausted)
	return exhausted, err
}
