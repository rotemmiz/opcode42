package session

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

// V2Location identifies a local session directory on the native wire.
type V2Location struct {
	Directory string `json:"directory"`
}

// V2Move is the resolved destination carried by an inbox move and its event.
type V2Move struct {
	Location  V2Location `json:"location"`
	ProjectID string     `json:"projectID"`
	Subpath   string     `json:"subpath"`
}

// ApplyV2Move projects a new location and settles the corresponding inbox
// control in one transaction. Idle moves supersede pending move controls.
func (s *Store) ApplyV2Move(ctx context.Context, sessionID string, move V2Move, inboxID, source string) ([]V2MutationEvent, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	seq, err := currentV2Sequence(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	var previous V2Move
	if err := tx.QueryRowContext(ctx, `SELECT directory, project_id, COALESCE(path, '') FROM session WHERE id = ?`, sessionID).
		Scan(&previous.Location.Directory, &previous.ProjectID, &previous.Subpath); err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	var events []V2MutationEvent
	add := func(kind, itemID string, target *V2Move) {
		seq++
		events = append(events, V2MutationEvent{ID: id.Ascending(id.Event), Type: kind, Created: now, Sequence: seq, Version: 1, Directory: source,
			Data: V2MutationData{SessionID: sessionID, InboxID: itemID, V2Move: target}})
	}
	if inboxID != "" {
		var removed string
		err := tx.QueryRowContext(ctx, `DELETE FROM session_v2_inbox
			WHERE session_id = ? AND type = 'move' AND id = ? RETURNING id`, sessionID, inboxID).Scan(&removed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInboxNotFound
		}
		if err != nil {
			return nil, err
		}
		add("session.inbox.delivered", removed, nil)
	} else {
		pending, err := pendingV2Moves(ctx, tx, sessionID)
		if err != nil {
			return nil, err
		}
		if len(pending) > 0 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM session_v2_inbox WHERE session_id = ? AND type = 'move'", sessionID); err != nil {
				return nil, err
			}
			for _, id := range pending {
				add("session.inbox.cancelled", id, nil)
			}
		}
	}
	add("session.moved", "", &move)
	moved := events[len(events)-1]
	data := moved.Data
	data.Previous = previous
	message, err := v2MutationMessage(moved.ID, "location-switched", now, data)
	if err != nil {
		return nil, err
	}
	if err := transcript.AppendNativeEvent(ctx, tx, sessionID, message, seq); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session SET directory = ?, project_id = ?, path = ?, time_updated = ?
		WHERE id = ?`, move.Location.Directory, move.ProjectID, move.Subpath, now, sessionID); err != nil {
		return nil, err
	}
	if err := commitV2InboxChange(ctx, tx, sessionID, seq); err != nil {
		return nil, err
	}
	return events, nil
}

func pendingV2Moves(ctx context.Context, tx *sql.Tx, sessionID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM session_v2_inbox WHERE session_id = ? AND type = 'move' ORDER BY sequence", sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
