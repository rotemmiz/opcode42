package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rotemmiz/opcode42/internal/transcript"
)

// V2TurnChange projects a durable turn event and its transcript or session state
// in the same transaction that advances the session sequence.
type V2TurnChange struct {
	Append                  []json.RawMessage
	Update                  json.RawMessage
	Started                 *int64
	Claim                   *V2ExecutionClaim
	PreviousClaim           string
	Completed               *int64
	Updated                 *int64
	Outcome                 string
	Tokens                  *Tokens
	Cost                    float64
	AdvanceInstructionEpoch bool
}

// CommitV2TurnEvent is called before publishing each durable turn event.
func (s *Store) CommitV2TurnEvent(ctx context.Context, sessionID string, change V2TurnChange) (int64, error) {
	seq, _, err := s.commitV2TurnEvent(ctx, sessionID, change, nil)
	return seq, err
}

// V2ParentNotice binds an inbox item to the child execution and original parent.
type V2ParentNotice struct {
	ClaimID    string
	JobReceipt string
	Parent     ReadRow
	Item       InboxItem
	Wake       bool
}

// CommitV2TurnAndNotify releases the child and admits its parent notice together.
func (s *Store) CommitV2TurnAndNotify(ctx context.Context, sessionID string, change V2TurnChange, notice V2ParentNotice) (int64, int64, error) {
	return s.commitV2TurnEvent(ctx, sessionID, change, &notice)
}

func (s *Store) commitV2TurnEvent(ctx context.Context, sessionID string, change V2TurnChange, notice *V2ParentNotice) (int64, int64, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if notice != nil {
		var owns bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM session_v2_execution_claim WHERE session_id = ? AND id = ?)`,
			sessionID, notice.ClaimID).Scan(&owns)
		if err != nil {
			return 0, 0, err
		}
		if !owns {
			return 0, 0, ErrV2ExecutionClaimChanged
		}
	}
	seq, err := projectV2TurnEvent(ctx, tx, sessionID, change)
	if err != nil {
		return 0, 0, err
	}
	var noticeSeq int64
	if notice != nil {
		if notice.JobReceipt != "" {
			if _, err := tx.ExecContext(ctx, "DELETE FROM session_v2_subagent_job WHERE child_id = ? AND receipt_id = ?", sessionID, notice.JobReceipt); err != nil {
				return 0, 0, err
			}
		}
		if notice.Item.ID != "" {
			noticeSeq, err = enqueueV2ParentNotice(ctx, tx, sessionID, *notice)
			if err != nil {
				return 0, 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return seq, noticeSeq, nil
}

func projectV2TurnEvent(ctx context.Context, tx *sql.Tx, sessionID string, change V2TurnChange) (int64, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM session WHERE id = ?)", sessionID).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, ErrNotFound
	}
	seq, err := currentV2Sequence(ctx, tx, sessionID)
	if err != nil {
		return 0, err
	}
	seq++

	if len(change.Update) > 0 {
		if err := transcript.UpdateNative(ctx, tx, sessionID, change.Update); err != nil {
			return 0, err
		}
	}
	if err := appendV2Projection(ctx, tx, sessionID, change.Append, seq); err != nil {
		return 0, err
	}

	switch {
	case change.Started != nil:
		if change.Claim != nil {
			if err := writeV2ExecutionClaim(ctx, tx, *change.Claim, change.PreviousClaim); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_v2_fields (session_id, title_present, time_busy)
			VALUES (?, 1, ?) ON CONFLICT(session_id) DO UPDATE SET time_busy = excluded.time_busy`,
			sessionID, *change.Started); err != nil {
			return 0, fmt.Errorf("project V2 execution start: %w", err)
		}
	case change.Completed != nil:
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_v2_fields (session_id, title_present, time_idle, outcome)
			VALUES (?, 1, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET time_idle = excluded.time_idle, outcome = excluded.outcome`,
			sessionID, *change.Completed, change.Outcome); err != nil {
			return 0, fmt.Errorf("project V2 execution completion: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE session SET time_updated = ? WHERE id = ?", *change.Completed, sessionID); err != nil {
			return 0, err
		}
	}
	if change.Tokens != nil {
		tokens := change.Tokens
		if _, err := tx.ExecContext(ctx, `
			UPDATE session SET cost = cost + ?, tokens_input = tokens_input + ?,
				tokens_output = tokens_output + ?, tokens_reasoning = tokens_reasoning + ?,
				tokens_cache_read = tokens_cache_read + ?, tokens_cache_write = tokens_cache_write + ?
			WHERE id = ?`,
			change.Cost, tokens.Input, tokens.Output, tokens.Reasoning, tokens.Cache.Read, tokens.Cache.Write, sessionID); err != nil {
			return 0, fmt.Errorf("project V2 model usage: %w", err)
		}
	}
	if change.Updated != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE session SET time_updated = MAX(time_updated, ?) WHERE id = ?", *change.Updated, sessionID); err != nil {
			return 0, fmt.Errorf("update V2 session activity: %w", err)
		}
	}
	if change.AdvanceInstructionEpoch {
		_, observed, err := readV2InstructionState(ctx, tx, sessionID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if err == nil {
			baseline := V2InstructionBaseline{Text: baselineV2Instructions(observed), Sequence: seq}
			if err := writeV2InstructionState(ctx, tx, sessionID, baseline, observed, seq); err != nil {
				return 0, err
			}
		}
	}
	if err := recordV2Sequence(ctx, tx, sessionID, seq); err != nil {
		return 0, err
	}
	return seq, nil
}

func appendV2Projection(ctx context.Context, tx *sql.Tx, sessionID string, records []json.RawMessage, seq int64) error {
	if len(records) == 1 {
		return transcript.AppendNativeEvent(ctx, tx, sessionID, records[0], seq)
	}
	// Older callers may append a batch for one event without individual slots.
	return transcript.AppendNativeBatch(ctx, tx, sessionID, records)
}

// V2MessageIDReserved reports whether the inbox or transcript owns a V2
// message ID. Callers hold the native mutation lock through admission.
func (s *Store) V2MessageIDReserved(ctx context.Context, messageID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM session_transcript WHERE id = ?
			UNION ALL
			SELECT 1 FROM session_v2_inbox WHERE id = ?
		)`, messageID, messageID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check V2 message ID reservation: %w", err)
	}
	return exists, nil
}
