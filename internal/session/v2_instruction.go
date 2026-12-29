package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// V2InstructionEntry is a current instruction exposed by the V2 API.
type V2InstructionEntry struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type v2InstructionSnapshot struct {
	V2InstructionEntry
	Removed bool `json:"removed"`
}

// ListV2Instructions returns the active entries in key order.
func (s *Store) ListV2Instructions(ctx context.Context, sessionID string) ([]V2InstructionEntry, error) {
	rows, err := readV2Instructions(ctx, s.db, sessionID, false)
	if err != nil {
		return nil, err
	}
	entries := make([]V2InstructionEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, row.V2InstructionEntry)
	}
	return entries, nil
}

// PutV2Instruction sets a compact JSON value without changing session activity.
func (s *Store) PutV2Instruction(ctx context.Context, sessionID, key string, value json.RawMessage) error {
	return s.writeV2Instruction(ctx, sessionID, `
		INSERT INTO session_v2_instruction_entry (session_id, key, value) VALUES (?, ?, ?)
		ON CONFLICT(session_id, key) DO UPDATE SET value = excluded.value WHERE value IS NOT excluded.value`, key, string(value))
}

// RemoveV2Instruction tombstones a live entry. SQL NULL distinguishes it from JSON null.
func (s *Store) RemoveV2Instruction(ctx context.Context, sessionID, key string) error {
	return s.writeV2Instruction(ctx, sessionID, `
		UPDATE session_v2_instruction_entry SET value = NULL WHERE session_id = ? AND key = ? AND value IS NOT NULL`, key)
}

func (s *Store) writeV2Instruction(ctx context.Context, sessionID, query string, args ...any) error {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM session WHERE id = ?)", sessionID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, query, append([]any{sessionID}, args...)...); err != nil {
		return fmt.Errorf("write V2 instruction entry: %w", err)
	}
	return tx.Commit()
}

func readV2Instructions(ctx context.Context, query interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, sessionID string, includeRemoved bool) ([]v2InstructionSnapshot, error) {
	rows, err := query.QueryContext(ctx, `
		SELECT entry.key, entry.value FROM session
		LEFT JOIN session_v2_instruction_entry AS entry ON entry.session_id = session.id
			AND (? OR entry.value IS NOT NULL)
		WHERE session.id = ? ORDER BY entry.key`, includeRemoved, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list V2 instruction entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	entries := make([]v2InstructionSnapshot, 0)
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	for {
		var key sql.NullString
		var value []byte
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		if key.Valid {
			entries = append(entries, v2InstructionSnapshot{V2InstructionEntry{key.String, value}, value == nil})
		}
		if !rows.Next() {
			return entries, rows.Err()
		}
	}
}

func forkV2Instructions(ctx context.Context, tx *sql.Tx, sourceID, childID string) ([]v2InstructionSnapshot, map[string]string, error) {
	entries, err := readV2Instructions(ctx, tx, sourceID, true)
	if err != nil {
		return nil, nil, err
	}
	if len(entries) > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_v2_instruction_entry (session_id, key, value)
			SELECT ?, key, value FROM session_v2_instruction_entry WHERE session_id = ?`, childID, sourceID); err != nil {
			return nil, nil, err
		}
	}
	_, current, err := readV2InstructionState(ctx, tx, sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return entries, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	hashes := make(map[string]string, len(current))
	for key, value := range current {
		if !strings.Contains(key, "/") {
			key = "api/" + key
		}
		hashes[key] = value.Hash
	}
	baseline := V2InstructionBaseline{Text: baselineV2Instructions(current)}
	return entries, hashes, writeV2InstructionState(ctx, tx, childID, baseline, current, 0)
}
