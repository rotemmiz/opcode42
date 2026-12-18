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
	"github.com/rotemmiz/opcode42/internal/media"
	"github.com/rotemmiz/opcode42/internal/storage"
)

// ErrSessionNotFound is returned when the requested session does not exist.
var ErrSessionNotFound = errors.New("transcript session not found")

// ErrNativeRecordExists identifies a duplicate transcript ID in a strict batch.
var ErrNativeRecordExists = errors.New("native transcript record already exists")

// Store reads the durable session transcript.
type Store struct{ db *storage.DB }

// NewStore returns a store backed by db.
func NewStore(db *storage.DB) *Store { return &Store{db: db} }

// Filter selects a page in ascending or descending insertion order.
type Filter struct {
	MessageID          string
	Order              string
	Type               string
	Limit              int
	Anchor             *Anchor
	Media              MediaProjection
	status             string
	fromSequence       int64
	beforeSequence     int64
	minSystemPosition  int64
	retireInstructions bool
}

// MediaProjection selects the representation of media in native transcript rows.
type MediaProjection uint8

const (
	// MediaInline hydrates attachments in the wire format used by exports.
	MediaInline MediaProjection = iota
	// MediaRefs describes stored references for clients that fetch their own bytes.
	MediaRefs
	// MediaStored retains the database representation when copying rows.
	MediaStored
)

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
	entry, err := decodeNativeRecord(record)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	inserted, err := insertNativeRecord(ctx, tx, sessionID, entry)
	if err != nil {
		return err
	}
	if !inserted {
		var storedSession string
		var storedBody sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT session_id, native FROM session_transcript WHERE id = ?", entry.ID).
			Scan(&storedSession, &storedBody); err != nil {
			return err
		}
		if storedSession != sessionID || !storedBody.Valid || storedBody.String != string(entry.Native) {
			return fmt.Errorf("native transcript record %q conflicts with an existing record", entry.ID)
		}
	}
	return tx.Commit()
}

// AppendNativeBatch inserts unnumbered records in order in the caller's transaction.
func AppendNativeBatch(ctx context.Context, tx *sql.Tx, sessionID string, records []json.RawMessage) error {
	for _, record := range records {
		if _, err := appendNativeRecord(ctx, tx, sessionID, record); err != nil {
			return err
		}
	}
	return nil
}

// AppendNativeEvent stores a record and its aggregate sequence in the caller's transaction.
func AppendNativeEvent(ctx context.Context, tx *sql.Tx, sessionID string, record json.RawMessage, sequence int64) error {
	messageID, err := appendNativeRecord(ctx, tx, sessionID, record)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_transcript_event_sequence (message_id, event_sequence)
		VALUES (?, ?)`, messageID, sequence); err != nil {
		return fmt.Errorf("persist transcript event sequence for %q: %w", messageID, err)
	}
	return nil
}

func appendNativeRecord(ctx context.Context, tx *sql.Tx, sessionID string, record json.RawMessage) (string, error) {
	entry, err := decodeNativeRecord(record)
	if err != nil {
		return "", err
	}
	native, blobs, err := media.SplitSessionPayload(ctx, entry.Native, entry.Type)
	if err != nil {
		return "", err
	}
	entry.Native = native
	inserted, err := insertNativeRecord(ctx, tx, sessionID, entry)
	if err != nil {
		return "", err
	}
	if !inserted {
		return "", fmt.Errorf("%w: %q", ErrNativeRecordExists, entry.ID)
	}
	return entry.ID, media.SaveSessionRefs(ctx, tx, media.SessionOwner{ID: entry.ID}, blobs, false)
}

// EventSequencesInTx returns the saved aggregate sequence of each numbered message.
// Legacy and older native messages may have no recorded event sequence.
func EventSequencesInTx(ctx context.Context, tx *sql.Tx, sessionID string) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT entry.id, numbered.event_sequence
		FROM session_transcript AS entry JOIN session_transcript_event_sequence AS numbered ON numbered.message_id = entry.id
		WHERE entry.session_id = ?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	sequences := make(map[string]int64)
	for rows.Next() {
		var id string
		var sequence int64
		if err := rows.Scan(&id, &sequence); err != nil {
			return nil, err
		}
		sequences[id] = sequence
	}
	return sequences, rows.Err()
}

// CheckNativeBatch checks IDs in the caller's transaction against the ledger
// and the other records in the batch.
func CheckNativeBatch(ctx context.Context, tx *sql.Tx, records []json.RawMessage) error {
	if len(records) == 0 {
		return nil
	}
	ids := make([]string, 0, len(records))
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		entry, err := decodeNativeRecord(record)
		if err != nil {
			return err
		}
		if _, exists := seen[entry.ID]; exists {
			return fmt.Errorf("%w: %q", ErrNativeRecordExists, entry.ID)
		}
		seen[entry.ID] = struct{}{}
		ids = append(ids, entry.ID)
	}

	// A JSON array uses one SQL parameter even for a large import.
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM json_each(?) AS candidate
			WHERE EXISTS (SELECT 1 FROM session_transcript WHERE id = candidate.value)
		)`, string(encoded)).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrNativeRecordExists
	}
	return nil
}

func decodeNativeRecord(record json.RawMessage) (Entry, error) {
	var envelope struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(record, &envelope); err != nil {
		return Entry{}, fmt.Errorf("decode native transcript record: %w", err)
	}
	if !strings.HasPrefix(envelope.ID, "msg_") {
		return Entry{}, errors.New("native transcript record id must start with msg_")
	}
	if envelope.Type == "" {
		return Entry{}, errors.New("native transcript record requires type")
	}
	return Entry{ID: envelope.ID, Type: envelope.Type, Native: record}, nil
}

func insertNativeRecord(ctx context.Context, tx *sql.Tx, sessionID string, entry Entry) (bool, error) {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO session_transcript (id, session_id, type, native)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO NOTHING`, entry.ID, sessionID, entry.Type, string(entry.Native))
	if err != nil {
		return false, fmt.Errorf("insert native transcript record %q: %w", entry.ID, err)
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// HasUnansweredSkill reports whether an activation follows the last assistant message.
func (s *Store) HasUnansweredSkill(ctx context.Context, sessionID string) (bool, error) {
	var latest string
	err := s.db.QueryRowContext(ctx, `
		SELECT type FROM session_transcript
		WHERE session_id = ? AND type IN ('skill', 'assistant')
		ORDER BY sequence DESC LIMIT 1`, sessionID).Scan(&latest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return latest == "skill", err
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
	entries, err := ListInTx(ctx, tx, sessionID, filter)
	if err != nil {
		return nil, err
	}
	return entries, tx.Commit()
}

// ListInTx reads the transcript and legacy parts for a known session in the caller's transaction.
func ListInTx(ctx context.Context, tx *sql.Tx, sessionID string, filter Filter) ([]Entry, error) {
	previous := filter.Anchor != nil && filter.Anchor.Direction == "previous"
	order, comparison := "DESC", "<"
	if (filter.Order == "asc") != previous {
		order, comparison = "ASC", ">"
	}
	where := "WHERE session_id = ?"
	args := []any{sessionID}
	if filter.MessageID != "" {
		where += " AND id = ?"
		args = append(args, filter.MessageID)
	}
	if filter.Anchor != nil {
		where += " AND sequence " + comparison + " (SELECT sequence FROM session_transcript WHERE id = ? AND session_id = ?)"
		args = append(args, filter.Anchor.ID, sessionID)
	}
	if filter.Type != "" {
		where += " AND type = ?"
		args = append(args, filter.Type)
	}
	if filter.status != "" {
		where += " AND json_extract(native, '$.status') = ?"
		args = append(args, filter.status)
	}
	if filter.fromSequence > 0 {
		where += " AND sequence >= ?"
		args = append(args, filter.fromSequence)
	}
	if filter.beforeSequence > 0 {
		where += " AND sequence < ?"
		args = append(args, filter.beforeSequence)
	}
	if filter.minSystemPosition > 0 {
		where += " AND (type != 'system' OR sequence >= ?)"
		args = append(args, filter.minSystemPosition)
	}
	if filter.retireInstructions {
		where += ` AND (type != 'system' OR COALESCE(json_extract(native, '$.metadata.notice'), '') != 'instructions' OR EXISTS (
			SELECT 1 FROM session_v2_instruction_state AS instruction_state
			LEFT JOIN session_transcript_event_sequence AS numbered ON numbered.message_id = session_transcript.id
			WHERE instruction_state.session_id = session_transcript.session_id
				AND COALESCE(numbered.event_sequence, 0) >= instruction_state.epoch_start))`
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
				return nil, &DecodeError{MessageID: entry.ID, Err: err}
			}
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if filter.Media != MediaStored {
		for i := range entries {
			entry := &entries[i]
			owner := media.SessionOwner{ID: entry.ID}
			entry.Native, err = media.ProjectSessionPayload(ctx, tx, owner, entry.Native, entry.Type, filter.Media == MediaRefs)
			if err != nil {
				return nil, err
			}
		}
	}
	if previous {
		slices.Reverse(entries)
	}
	return entries, nil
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
