package session

import (
	"context"
	"database/sql"
	"errors"
)

// V1ExportCheckpoint is the committed prefix of a particular export file.
type V1ExportCheckpoint struct {
	Digest   string
	Imported int64
	Offset   int64
}

// V1ExportImport opens or resumes the journal entry for an export file.
func (s *Store) V1ExportImport(ctx context.Context, digest string, total int64) (V1ExportCheckpoint, error) {
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO v1_export_import (digest, total) VALUES (?, ?) ON CONFLICT(digest) DO NOTHING`, digest, total); err != nil {
		return V1ExportCheckpoint{}, err
	}
	progress := V1ExportCheckpoint{Digest: digest}
	err := s.db.QueryRowContext(ctx, `SELECT imported, byte_offset FROM v1_export_import WHERE digest = ?`, digest).
		Scan(&progress.Imported, &progress.Offset)
	return progress, err
}

// V1ExportImportPending reports whether an earlier file still needs importing.
func (s *Store) V1ExportImportPending(ctx context.Context) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM v1_export_import WHERE imported < total)`).Scan(&pending)
	return pending, err
}

// Advance the journal in the same transaction as the imported session.
func (c V1ExportCheckpoint) advance(ctx context.Context, tx *sql.Tx, nextOffset int64) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE v1_export_import SET imported = imported + 1, byte_offset = ?
		WHERE digest = ? AND imported = ? AND byte_offset = ? AND imported < total AND byte_offset < ?`,
		nextOffset, c.Digest, c.Imported, c.Offset, nextOffset)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errors.New("V1 export import checkpoint changed")
	}
	return nil
}
