package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rotemmiz/opcode42/internal/transcript"
)

// CompleteV2SessionShell commits a finished shell and its pending result
// notification together. It reserves two consecutive event sequences. A
// repeated completion of the same shell changes neither the inbox nor history.
func (s *Store) CompleteV2SessionShell(ctx context.Context, record json.RawMessage, notification InboxItem) (endedSeq, inboxSeq int64, err error) {
	var shell struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		ShellID string `json:"shellID"`
		Time    struct {
			Completed *int64 `json:"completed"`
		} `json:"time"`
	}
	if err := json.Unmarshal(record, &shell); err != nil {
		return 0, 0, fmt.Errorf("decode completed V2 shell: %w", err)
	}
	if shell.Type != "shell" || shell.ID == "" || shell.ShellID == "" || shell.Time.Completed == nil {
		return 0, 0, errors.New("V2 shell completion requires a completed shell record")
	}
	if notification.Type != "synthetic" || notification.Delivery != "steer" ||
		notification.ID == "" || notification.ID == shell.ID || !json.Valid(notification.Payload) {
		return 0, 0, errors.New("V2 shell completion requires a pending synthetic notification")
	}

	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	seq, err := currentV2Sequence(ctx, tx, notification.SessionID)
	if err != nil {
		return 0, 0, err
	}
	var currentShellID string
	var completed bool
	err = tx.QueryRowContext(ctx, `
		SELECT json_extract(native, '$.shellID'), json_extract(native, '$.time.completed') IS NOT NULL
		FROM session_transcript WHERE session_id = ? AND id = ? AND type = 'shell'`,
		notification.SessionID, shell.ID).Scan(&currentShellID, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, ErrNotFound
	}
	if err != nil {
		return 0, 0, fmt.Errorf("read admitted V2 shell: %w", err)
	}
	if currentShellID != shell.ShellID {
		return 0, 0, ErrInboxIDConflict
	}
	if completed {
		return 0, 0, nil
	}
	if _, _, found, err := findV2InboxReceipt(ctx, tx, notification); err != nil {
		return 0, 0, err
	} else if found {
		return 0, 0, ErrInboxIDConflict
	}
	if err := transcript.UpdateNative(ctx, tx, notification.SessionID, record); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_v2_inbox (id, session_id, type, created, payload, delivery)
		VALUES (?, ?, ?, ?, ?, ?)`, notification.ID, notification.SessionID, notification.Type,
		notification.Time.Created, string(notification.Payload), notification.Delivery); err != nil {
		return 0, 0, fmt.Errorf("insert V2 shell notification: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE session SET time_updated = MAX(time_updated, ?) WHERE id = ?",
		max(*shell.Time.Completed, notification.Time.Created), notification.SessionID); err != nil {
		return 0, 0, fmt.Errorf("update V2 shell activity: %w", err)
	}
	if err := commitV2InboxChange(ctx, tx, notification.SessionID, seq+2); err != nil {
		return 0, 0, err
	}
	return seq + 1, seq + 2, nil
}
