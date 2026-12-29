package session

import (
	"context"
	"database/sql"
)

func enqueueV2ParentNotice(ctx context.Context, tx *sql.Tx, childID string, notice V2ParentNotice) (int64, error) {
	var parentExists bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM session AS child JOIN session AS parent ON child.parent_id = parent.id
			WHERE child.id = ? AND parent.id = ? AND parent.slug = ? AND parent.time_created = ?
		)`, childID, notice.Item.SessionID, notice.Parent.Slug, notice.Parent.Time.Created).Scan(&parentExists)
	if err != nil || !parentExists {
		return 0, err
	}
	_, changed, seq, err := enqueueV2(ctx, tx, notice.Item)
	if err == nil && changed && notice.Wake {
		_, err = tx.ExecContext(ctx, "INSERT INTO session_v2_inbox_wake (inbox_id) VALUES (?)", notice.Item.ID)
	}
	return seq, err
}

// V2PendingInboxWakes lists idle sessions with a durable, undelivered wake.
func (s *Store) V2PendingInboxWakes(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT inbox.session_id FROM session_v2_inbox_wake AS wake
		JOIN session_v2_inbox AS inbox ON inbox.id = wake.inbox_id
		WHERE NOT EXISTS (SELECT 1 FROM session_v2_execution_claim WHERE session_id = inbox.session_id)
		ORDER BY inbox.session_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var sessions []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		sessions = append(sessions, id)
	}
	return sessions, rows.Err()
}

// RetireV2InboxWakes preserves queued items when an explicit interrupt retires their wakes.
func (s *Store) RetireV2InboxWakes(ctx context.Context, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM session_v2_inbox_wake WHERE inbox_id IN (SELECT id FROM session_v2_inbox WHERE session_id = ?)`, sessionID)
	return err
}
