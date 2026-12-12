package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
)

// ErrV2RevertBoundaryNotFound indicates that the revert message is absent from the session.
var ErrV2RevertBoundaryNotFound = errors.New("V2 revert boundary message not found")

// SetV2Revert stages a transcript boundary or clears the current marker when revert is nil.
func (s *Store) SetV2Revert(ctx context.Context, sessionID string, revert json.RawMessage) ([]V2MutationEvent, error) {
	return s.updateV2Projection(ctx, func(tx *sql.Tx) ([]V2MutationEvent, error) {
		current, err := readV2Revert(ctx, tx, sessionID)
		if err != nil {
			return nil, err
		}
		data := V2MutationData{SessionID: sessionID, Revert: revert}
		if revert == nil {
			var events []V2MutationEvent
			if current != nil {
				if err := deleteV2Revert(ctx, tx, sessionID); err != nil {
					return nil, err
				}
				events, err = recordV2Revert(ctx, tx, "session.revert.cleared", data)
				if err != nil {
					return nil, err
				}
			}
			execution, err := resumeV2AfterClear(ctx, tx, data)
			if err != nil {
				return nil, err
			}
			return append(events, execution...), nil
		}

		if _, _, err := v2RevertBoundary(ctx, tx, sessionID, revert); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_v2_revert (session_id, revert) VALUES (?, ?)
			ON CONFLICT(session_id) DO UPDATE SET revert = excluded.revert`, sessionID, string(revert)); err != nil {
			return nil, fmt.Errorf("stage V2 revert: %w", err)
		}
		return recordV2Revert(ctx, tx, "session.revert.staged", data)
	})
}

// CommitV2Revert removes the staged boundary and every subsequent message in transcript order.
func (s *Store) CommitV2Revert(ctx context.Context, sessionID string) ([]V2MutationEvent, error) {
	return s.updateV2Projection(ctx, func(tx *sql.Tx) ([]V2MutationEvent, error) {
		return commitV2Revert(ctx, tx, sessionID)
	})
}

func commitV2Revert(ctx context.Context, tx *sql.Tx, sessionID string) ([]V2MutationEvent, error) {
	revert, err := readV2Revert(ctx, tx, sessionID)
	if err != nil || revert == nil {
		return nil, err
	}
	id, boundary, err := v2RevertBoundary(ctx, tx, sessionID, revert)
	if err != nil {
		return nil, err
	}
	// Older transcript rows have no aggregate sequence. Reset their observed
	// state when the cut cannot be compared in the same sequence space.
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_v2_instruction_state WHERE session_id = ?
		AND through_seq >= COALESCE((SELECT event_sequence FROM session_transcript_event_sequence WHERE message_id = ?), 1)`,
		sessionID, id); err != nil {
		return nil, fmt.Errorf("rewind V2 instructions: %w", err)
	}
	// Deleting legacy messages also cascades to their parts and transcript entries.
	if _, err := tx.ExecContext(ctx, `
			DELETE FROM message WHERE id IN (
				SELECT legacy_message_id FROM session_transcript
				WHERE session_id = ? AND sequence >= ? AND legacy_message_id IS NOT NULL
			)`, sessionID, boundary); err != nil {
		return nil, fmt.Errorf("trim legacy messages for V2 revert: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_transcript WHERE session_id = ? AND sequence >= ?`,
		sessionID, boundary); err != nil {
		return nil, fmt.Errorf("trim transcript for V2 revert: %w", err)
	}
	if err := rewindV2Terminal(ctx, tx, sessionID); err != nil {
		return nil, err
	}
	if err := deleteV2Revert(ctx, tx, sessionID); err != nil {
		return nil, err
	}
	return recordV2Revert(ctx, tx, "session.revert.committed", V2MutationData{SessionID: sessionID, To: id})
}

// Clear resumes the session even when no revert was staged.
func resumeV2AfterClear(ctx context.Context, tx *sql.Tx, data V2MutationData) ([]V2MutationEvent, error) {
	now := time.Now().UnixMilli()
	started, err := recordV2Projection(ctx, tx, V2MutationEvent{
		Type: "session.execution.started", Created: now, Version: 1, Data: data,
	})
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_v2_fields (session_id, title_present, time_busy, time_idle, outcome)
		VALUES (?, 1, ?, ?, 'succeeded')
		ON CONFLICT(session_id) DO UPDATE SET time_busy = excluded.time_busy,
			time_idle = excluded.time_idle, outcome = excluded.outcome`, data.SessionID, now, now); err != nil {
		return nil, fmt.Errorf("project V2 execution after clear: %w", err)
	}
	idle, err := json.Marshal(struct {
		ID      string    `json:"id"`
		Type    string    `json:"type"`
		Time    InboxTime `json:"time"`
		Outcome string    `json:"outcome"`
	}{id.Ascending(id.Message), "idle", InboxTime{Created: now}, "succeeded"})
	if err != nil {
		return nil, err
	}
	completed, err := recordV2Projection(ctx, tx, V2MutationEvent{
		Type: "session.execution.succeeded", Created: now, Version: 1, Data: data,
	}, idle)
	if err != nil {
		return nil, err
	}
	return append(started, completed...), nil
}

func readV2Revert(ctx context.Context, tx *sql.Tx, sessionID string) (json.RawMessage, error) {
	var revert []byte
	err := tx.QueryRowContext(ctx, `SELECT staged.revert FROM session
		LEFT JOIN session_v2_revert AS staged ON staged.session_id = session.id
		WHERE session.id = ?`, sessionID).Scan(&revert)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read V2 revert: %w", err)
	}
	return revert, nil
}

func v2RevertBoundary(ctx context.Context, tx *sql.Tx, sessionID string, revert json.RawMessage) (string, int64, error) {
	var marker struct {
		MessageID string `json:"messageID"`
	}
	if err := json.Unmarshal(revert, &marker); err != nil {
		return "", 0, fmt.Errorf("decode V2 revert: %w", err)
	}
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT sequence FROM session_transcript WHERE session_id = ? AND id = ?`,
		sessionID, marker.MessageID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, fmt.Errorf("%w: %s", ErrV2RevertBoundaryNotFound, marker.MessageID)
	}
	if err != nil {
		return "", 0, fmt.Errorf("read V2 revert boundary: %w", err)
	}
	return marker.MessageID, seq, nil
}

func deleteV2Revert(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_v2_revert WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("clear V2 revert: %w", err)
	}
	return nil
}

func rewindV2Terminal(ctx context.Context, tx *sql.Tx, sessionID string) error {
	var idle sql.NullFloat64
	var outcome sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT json_extract(native, '$.time.created'), json_extract(native, '$.outcome')
		FROM session_transcript WHERE session_id = ? AND type = 'idle' ORDER BY sequence DESC LIMIT 1`, sessionID).
		Scan(&idle, &outcome)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read surviving V2 terminal: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session_v2_fields
		SET time_busy = CASE WHEN time_busy > COALESCE(time_idle, -1) THEN time_busy
			ELSE MIN(COALESCE(time_busy, ?), ?) END,
			time_idle = ?, outcome = ?
		WHERE session_id = ?`, idle, idle, idle, outcome, sessionID); err != nil {
		return fmt.Errorf("rewind V2 terminal: %w", err)
	}
	return nil
}

func recordV2Revert(ctx context.Context, tx *sql.Tx, kind string, data V2MutationData) ([]V2MutationEvent, error) {
	created := time.Now().UnixMilli()
	if kind != "session.revert.cleared" {
		if _, err := tx.ExecContext(ctx, `UPDATE session SET time_updated = ? WHERE id = ?`, created, data.SessionID); err != nil {
			return nil, fmt.Errorf("update V2 revert activity: %w", err)
		}
	}
	return recordV2Projection(ctx, tx, V2MutationEvent{Type: kind, Created: created, Version: 1, Data: data})
}
