package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// UpdateNative replaces the JSON for an existing native record without changing
// its transcript position. An update cannot cross sessions or record kinds.
func UpdateNative(ctx context.Context, tx *sql.Tx, sessionID string, record json.RawMessage) error {
	entry, err := decodeNativeRecord(record)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE session_transcript SET native = ?
		WHERE id = ? AND session_id = ? AND type = ? AND native IS NOT NULL`,
		string(entry.Native), entry.ID, sessionID, entry.Type)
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
	return nil
}
