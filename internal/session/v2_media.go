package session

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rotemmiz/opcode42/internal/media"
)

// ReadMediaV2 looks up a blob owned by an inbox or transcript row.
func (s *Store) ReadMediaV2(ctx context.Context, hash string, withBytes bool) (media.SessionBlob, error) {
	return media.ReadSessionBlob(ctx, s.db, hash, withBytes)
}

// InlineMediaV2 restores the legacy inline layout before a daemon downgrade.
func (s *Store) InlineMediaV2(ctx context.Context) error {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, source := range []struct {
		table, payload, owner string
		inbox                 bool
	}{
		{table: "session_transcript", payload: "native", owner: "message_id"},
		{table: "session_v2_inbox", payload: "payload", owner: "inbox_id", inbox: true},
	} {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT `+source.owner+
			` FROM session_v2_media_ref WHERE `+source.owner+` IS NOT NULL`)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			var kind, raw string
			if err := tx.QueryRowContext(ctx, "SELECT type, "+source.payload+" FROM "+source.table+" WHERE id = ?", id).
				Scan(&kind, &raw); err != nil {
				return err
			}
			owner := media.SessionOwner{ID: id, Inbox: source.inbox}
			payload, err := media.ProjectSessionPayload(ctx, tx, owner, json.RawMessage(raw), kind, false)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE "+source.table+" SET "+source.payload+" = ? WHERE id = ?", string(payload), id); err != nil {
				return err
			}
			if err := media.SaveSessionRefs(ctx, tx, owner, nil, true); err != nil {
				return fmt.Errorf("release inlined session media: %w", err)
			}
		}
	}
	return tx.Commit()
}
