package session

import (
	"context"
	"database/sql"
	"errors"
)

// EnqueueV2Compaction coalesces manual compactions while one is pending.
// A consumed ID or an ID owned by a different input remains a conflict.
func (s *Store) EnqueueV2Compaction(ctx context.Context, item InboxItem) (InboxItem, bool, int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return InboxItem{}, false, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if receipt, _, found, err := findV2InboxReceipt(ctx, tx, item); found || err != nil {
		return receipt, false, 0, err
	}
	pending, err := scanV2Inbox(tx.QueryRowContext(ctx, `SELECT id, session_id, type, delivery, created, payload
		FROM session_v2_inbox WHERE session_id = ? AND type = 'compaction' ORDER BY sequence LIMIT 1`, item.SessionID))
	if !errors.Is(err, sql.ErrNoRows) {
		return pending, false, 0, err
	}
	receipt, changed, seq, err := enqueueV2(ctx, tx, item)
	if err != nil || !changed {
		return receipt, changed, seq, err
	}
	if err := tx.Commit(); err != nil {
		return InboxItem{}, false, 0, err
	}
	return receipt, true, seq, nil
}
