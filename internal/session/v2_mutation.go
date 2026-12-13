package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// V2Patch holds the session fields accepted by the native update endpoint.
type V2Patch struct {
	Title       *string         `json:"title"`
	Metadata    json.RawMessage `json:"metadata"`
	Permissions json.RawMessage `json:"permissions"`
	Archived    *bool           `json:"archived"`
}

// V2MutationEvent is returned to the native handler after its projection commits.
type V2MutationEvent struct {
	ID       string
	Type     string
	Created  int64
	Sequence int64
	Version  int
	Data     V2MutationData
	// Directory scopes a location event or identifies the state to clear on deletion.
	Directory string
}

// V2ModelRef identifies a configured model and an optional requested variant.
type V2ModelRef struct {
	ID         string  `json:"id"`
	ProviderID string  `json:"providerID"`
	Variant    *string `json:"variant,omitempty"`
}

// V2MutationData is the projected payload for a durable session change.
type V2MutationData struct {
	*V2Move
	SessionID          string            `json:"sessionID,omitempty"`
	InboxID            string            `json:"inboxID,omitempty"`
	ParentID           string            `json:"parentID,omitempty"`
	Boundary           *V2ForkBoundary   `json:"boundary,omitempty"`
	Instructions       map[string]string `json:"instructions,omitempty"`
	InstructionEntries json.RawMessage   `json:"instructionEntries,omitempty"`
	Title              *string           `json:"title,omitempty"`
	Model              *V2ModelRef       `json:"model,omitempty"`
	Agent              *string           `json:"agent,omitempty"`
	Previous           any               `json:"previous,omitempty"`
	Idle               *float64          `json:"idle,omitempty"`
	Metadata           json.RawMessage   `json:"metadata,omitempty"`
	Permissions        json.RawMessage   `json:"permissions,omitempty"`
	Revert             json.RawMessage   `json:"revert,omitempty"`
	To                 string            `json:"to,omitempty"`
}

// Imports from older binaries may have V2 transcript records without a counter.
// A native creation reserves zero. A session with only V1 state starts at -1.
const v2LastSequence = `COALESCE(sequence.last_seq, NULLIF((
	SELECT COUNT(*) FROM session_transcript AS entry
	WHERE entry.session_id = session.id AND entry.native IS NOT NULL
), 0), CASE WHEN EXISTS (
	SELECT 1 FROM session_v2_fields AS fields WHERE fields.session_id = session.id
) THEN 0 ELSE -1 END)`

// V2LogWatermark reads the latest committed sequence for a local session log.
// A V1-only session has no watermark until it gains V2 history or a mutation.
func (s *Store) V2LogWatermark(ctx context.Context, id string) (*int64, error) {
	sequence, err := currentV2Sequence(ctx, s.db, id)
	if err != nil || sequence < 0 {
		return nil, err
	}
	return &sequence, nil
}

// UpdateV2 applies a native patch and reserves its event sequences in the same transaction.
func (s *Store) UpdateV2(ctx context.Context, id string, patch V2Patch) ([]V2MutationEvent, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var seq int64
	var archived bool
	err = tx.QueryRowContext(ctx, `
		SELECT `+v2LastSequence+`, session.time_archived IS NOT NULL
		FROM session LEFT JOIN session_v2_sequence AS sequence ON sequence.session_id = session.id
		WHERE session.id = ?`, id).Scan(&seq, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read V2 session mutation state: %w", err)
	}

	var events []V2MutationEvent
	addEvent := func(kind string, data V2MutationData) int64 {
		created := time.Now().UnixMilli()
		seq++
		data.SessionID = id
		events = append(events, V2MutationEvent{Type: kind, Created: created, Sequence: seq, Version: 1, Data: data})
		return created
	}
	var sets []string
	var args []any
	// An empty title requests title generation rather than clearing the title.
	if patch.Title != nil && *patch.Title != "" {
		sets = append(sets, "title = ?")
		args = append(args, *patch.Title)
		addEvent("session.renamed", V2MutationData{Title: patch.Title})
	}
	if patch.Metadata != nil {
		addEvent("session.metadata.updated", V2MutationData{Metadata: patch.Metadata})
	}
	if patch.Permissions != nil {
		addEvent("session.permissions", V2MutationData{Permissions: patch.Permissions})
	}
	if patch.Archived != nil && *patch.Archived != archived {
		sets = append(sets, "time_archived = ?")
		if *patch.Archived {
			archivedAt := addEvent("session.archived", V2MutationData{})
			args = append(args, archivedAt)
		} else {
			args = append(args, nil)
			addEvent("session.unarchived", V2MutationData{})
		}
	}
	if len(events) == 0 {
		return nil, nil
	}

	sets = append(sets, "time_updated = ?")
	args = append(args, events[len(events)-1].Created, id)
	if _, err := tx.ExecContext(ctx, "UPDATE session SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
		return nil, fmt.Errorf("update V2 session: %w", err)
	}
	if patch.Metadata != nil || patch.Permissions != nil {
		// A legacy session has no native fields row until its first V2-only
		// edit. Its existing title was always present in the V2 view.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_v2_fields (session_id, title_present, metadata, permissions)
			VALUES (?, 1, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET
				metadata = COALESCE(excluded.metadata, session_v2_fields.metadata),
				permissions = COALESCE(excluded.permissions, session_v2_fields.permissions)`,
			id, nullString(string(patch.Metadata)), nullString(string(patch.Permissions))); err != nil {
			return nil, fmt.Errorf("update native session fields: %w", err)
		}
	}
	if err := recordV2Sequence(ctx, tx, id, seq); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit V2 session update: %w", err)
	}
	return events, nil
}

const v2SessionDescendants = `
	WITH RECURSIVE descendants(id) AS (
		SELECT id FROM session WHERE id = ?
		UNION
		SELECT child.id FROM session AS child JOIN descendants AS parent ON child.parent_id = parent.id
	)`

// RemoveV2 deletes the entire session family in one transaction. It returns the
// delete events in parent-first order after committing the deletion.
func (s *Store) RemoveV2(ctx context.Context, id string) ([]V2MutationEvent, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	events, err := v2DeleteEvents(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, v2SessionDescendants+" DELETE FROM session WHERE id IN (SELECT id FROM descendants)", id); err != nil {
		return nil, fmt.Errorf("delete V2 session family: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit V2 session deletion: %w", err)
	}
	return events, nil
}

func v2DeleteEvents(ctx context.Context, tx *sql.Tx, root string) ([]V2MutationEvent, error) {
	rows, err := tx.QueryContext(ctx, v2SessionDescendants+`
		SELECT session.id, session.parent_id, session.directory, `+v2LastSequence+` FROM session
		JOIN descendants ON descendants.id = session.id
		LEFT JOIN session_v2_sequence AS sequence ON sequence.session_id = session.id
		ORDER BY time_updated DESC, session.id DESC`, root)
	if err != nil {
		return nil, fmt.Errorf("read V2 session family: %w", err)
	}
	defer func() { _ = rows.Close() }()

	children := make(map[string][]string)
	type member struct {
		directory string
		sequence  int64
	}
	members := make(map[string]member)
	for rows.Next() {
		var id string
		var parent sql.NullString
		var entry member
		if err := rows.Scan(&id, &parent, &entry.directory, &entry.sequence); err != nil {
			return nil, fmt.Errorf("read V2 session family member: %w", err)
		}
		if id != root {
			children[parent.String] = append(children[parent.String], id)
		}
		members[id] = entry
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read V2 session family: %w", err)
	}
	if len(members) == 0 {
		return nil, ErrNotFound
	}

	events := make([]V2MutationEvent, 0, len(members))
	var appendFamily func(string)
	appendFamily = func(id string) {
		entry := members[id]
		events = append(events, V2MutationEvent{
			Type: "session.deleted", Created: time.Now().UnixMilli(), Sequence: entry.sequence + 1, Version: 2,
			Data: V2MutationData{SessionID: id}, Directory: entry.directory,
		})
		for _, child := range children[id] {
			appendFamily(child)
		}
	}
	appendFamily(root)
	return events, nil
}

func (s *Store) beginV2Mutation(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	// Reserve SQLite's writer lock before reading the session or its sequence.
	if _, err := tx.ExecContext(ctx, "UPDATE session SET id = id WHERE 0"); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("lock V2 session mutation: %w", err)
	}
	return tx, nil
}

func recordV2Sequence(ctx context.Context, tx *sql.Tx, id string, seq int64) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO session_v2_sequence (session_id, last_seq) VALUES (?, ?)
		ON CONFLICT(session_id) DO UPDATE SET last_seq = excluded.last_seq`, id, seq)
	if err != nil {
		return fmt.Errorf("persist V2 session sequence: %w", err)
	}
	return nil
}
