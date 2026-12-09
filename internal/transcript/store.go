package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/message"
	"github.com/rotemmiz/opcode42/internal/storage"
)

// ErrSessionNotFound is returned when the requested session does not exist.
var ErrSessionNotFound = errors.New("transcript session not found")

// Store reads the durable session transcript.
type Store struct{ db *storage.DB }

// NewStore returns a store backed by db.
func NewStore(db *storage.DB) *Store { return &Store{db: db} }

// Filter selects a page in ascending or descending insertion order.
type Filter struct {
	Order  string
	Type   string
	Limit  int
	Anchor *Anchor
}

// Anchor identifies the exclusive boundary for the next or previous page.
type Anchor struct {
	ID        string
	Direction string
}

// Entry holds either a native V2 record or a V1 message and its parts.
type Entry struct {
	ID              string
	Type            string
	Native          json.RawMessage
	Legacy          *message.WithParts
	LegacyPartTimes map[string]int64
}

// AppendNative persists a V2 record in arrival order. Repeating an identical
// write succeeds without changing its position. A conflicting ID fails.
func (s *Store) AppendNative(ctx context.Context, sessionID string, record json.RawMessage) error {
	var envelope struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(record, &envelope); err != nil {
		return fmt.Errorf("decode native transcript record: %w", err)
	}
	if !strings.HasPrefix(envelope.ID, "msg_") {
		return errors.New("native transcript record id must start with msg_")
	}
	if envelope.Type == "" {
		return errors.New("native transcript record requires type")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	body := string(record)
	result, err := tx.ExecContext(ctx, `
		INSERT INTO session_transcript (id, session_id, type, native)
		SELECT ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM session_transcript WHERE id = ?)`,
		envelope.ID, sessionID, envelope.Type, body, envelope.ID)
	if err != nil {
		return fmt.Errorf("insert native transcript record %q: %w", envelope.ID, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		var storedSession string
		var storedBody sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT session_id, native FROM session_transcript WHERE id = ?", envelope.ID).
			Scan(&storedSession, &storedBody); err != nil {
			return err
		}
		if storedSession != sessionID || !storedBody.Valid || storedBody.String != body {
			return fmt.Errorf("native transcript record %q conflicts with an existing record", envelope.ID)
		}
	}
	return tx.Commit()
}

// List resolves the session and anchor and loads legacy parts in the same
// snapshot. An anchor outside the session returns an empty page.
func (s *Store) List(ctx context.Context, sessionID string, filter Filter) ([]Entry, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM session WHERE id = ?)", sessionID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrSessionNotFound
	}

	previous := filter.Anchor != nil && filter.Anchor.Direction == "previous"
	order, comparison := "DESC", "<"
	if (filter.Order == "asc") != previous {
		order, comparison = "ASC", ">"
	}
	where := "WHERE session_id = ?"
	args := []any{sessionID}
	if filter.Anchor != nil {
		where += " AND sequence " + comparison + " (SELECT sequence FROM session_transcript WHERE id = ? AND session_id = ?)"
		args = append(args, filter.Anchor.ID, sessionID)
	}
	if filter.Type != "" {
		where += " AND type = ?"
		args = append(args, filter.Type)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = -1 // The HTTP query sets its own default and validates explicit limits.
	}
	args = append(args, limit)
	rows, err := tx.QueryContext(ctx, `
		WITH page AS (
			SELECT id, session_id, type, sequence, native, legacy_message_id FROM session_transcript
			`+where+` ORDER BY sequence `+order+` LIMIT ?
		)
		SELECT page.id, page.type, page.native, message.data,
			(SELECT json_group_array(json_object('id', part.id, 'created', part.time_created, 'data', part.data) ORDER BY part.id)
			 FROM part WHERE part.message_id = page.legacy_message_id AND part.session_id = page.session_id)
		FROM page LEFT JOIN message ON message.id = page.legacy_message_id AND message.session_id = page.session_id
		ORDER BY page.sequence `+order, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	entries := []Entry{}
	for rows.Next() {
		var entry Entry
		var native, legacy sql.NullString
		var parts string
		if err := rows.Scan(&entry.ID, &entry.Type, &native, &legacy, &parts); err != nil {
			return nil, err
		}
		if native.Valid {
			entry.Native = json.RawMessage(native.String)
		} else {
			if err := decodeLegacy(&entry, legacy.String, parts); err != nil {
				return nil, fmt.Errorf("decode transcript record %q: %w", entry.ID, err)
			}
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if previous {
		slices.Reverse(entries)
	}
	return entries, tx.Commit()
}

func decodeLegacy(entry *Entry, data, parts string) error {
	info, err := message.UnmarshalInfo([]byte(data))
	if err != nil {
		return err
	}
	var storedParts []struct {
		ID      string `json:"id"`
		Created int64  `json:"created"`
		Data    string `json:"data"`
	}
	if err := json.Unmarshal([]byte(parts), &storedParts); err != nil {
		return err
	}
	legacy := &message.WithParts{Info: info, Parts: make([]message.Part, 0, len(storedParts))}
	partTimes := make(map[string]int64, len(storedParts))
	for _, stored := range storedParts {
		part, err := message.UnmarshalPart([]byte(stored.Data))
		if err != nil {
			return err
		}
		legacy.Parts = append(legacy.Parts, part)
		partTimes[stored.ID] = stored.Created
	}
	entry.Legacy = legacy
	entry.LegacyPartTimes = partTimes
	return nil
}
