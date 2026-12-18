package transcript

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

// DecodeError identifies a stored record that cannot be read.
type DecodeError struct {
	MessageID string
	Err       error
}

func (err *DecodeError) Error() string {
	return fmt.Sprintf("decode transcript record %q: %v", err.MessageID, err.Err)
}

func (err *DecodeError) Unwrap() error { return err.Err }

// ContextWindow includes the active window and the earlier records a summary
// keeps as recent text. A nil Kept slice means the checkpoint has no reference.
type ContextWindow struct {
	Entries []Entry
	Kept    []Entry
	Native  []llm.ModelMessage
}

// ContextBoundary selects which completed checkpoints can bound a read.
type ContextBoundary struct {
	local          bool
	provider       string
	model          string
	encryptedState bool
}

var (
	// LatestContext includes provider-native compactions for model-neutral readers.
	LatestContext = ContextBoundary{}
	// LocalContext skips provider-native checkpoints on transports that cannot replay them.
	LocalContext = ContextBoundary{local: true}
)

// ModelContext replays replacement windows written by the selected model.
func ModelContext(providerID, modelID string, encryptedState bool) ContextBoundary {
	return ContextBoundary{local: true, provider: providerID, model: modelID, encryptedState: encryptedState}
}

const providerCheckpoint = `(json_type(native, '$.native.messages') IS NOT NULL OR json_type(native, '$.providerContext') IS 'object')`

// RunningCompactions reads stale checkpoints newest first for worker recovery.
func (s *Store) RunningCompactions(ctx context.Context, sessionID string) ([]Entry, error) {
	return s.List(ctx, sessionID, Filter{Order: "desc", Type: "compaction", status: "running"})
}

// Context reads a window starting at the latest eligible completed compaction.
func (s *Store) Context(ctx context.Context, sessionID string, boundary ContextBoundary) (ContextWindow, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ContextWindow{}, err
	}
	defer func() { _ = tx.Rollback() }()
	window, err := ContextInTx(ctx, tx, sessionID, boundary)
	if err != nil {
		return ContextWindow{}, err
	}
	return window, tx.Commit()
}

// ContextInTx reads the same window within a caller's instruction-state snapshot.
func ContextInTx(ctx context.Context, tx *sql.Tx, sessionID string, boundary ContextBoundary) (ContextWindow, error) {
	var checkpoint int64
	var latestProviderCheckpoint int64
	var keepID string
	var replay []llm.ModelMessage
	var before int64
	var checkpointProvider string
	if boundary.encryptedState {
		checkpointProvider = boundary.provider
	}
	for {
		var native sql.NullString
		err := tx.QueryRowContext(ctx, `WITH latest AS (
			SELECT sequence, json_extract(native, '$.metadata.keepID') AS keep_id,
				CASE WHEN ?3 <> '' THEN json_extract(native, '$.native.messages') END AS native_window
			FROM session_transcript
			WHERE session_id = ?1 AND type = 'compaction' AND json_extract(native, '$.status') = 'completed'
			AND (NOT ?2 OR NOT `+providerCheckpoint+` OR
				(?3 <> '' AND json_extract(native, '$.model.providerID') = ?3 AND json_extract(native, '$.model.id') = ?4
					AND json_type(native, '$.native.messages') = 'array'))
			AND (?5 = 0 OR sequence < ?5)
			ORDER BY sequence DESC LIMIT 1
		) SELECT COALESCE(latest.sequence, 0), COALESCE(latest.keep_id, ''), COALESCE((
			SELECT sequence FROM session_transcript WHERE ?2 AND session_id = ?1 AND type = 'compaction'
			AND json_extract(native, '$.status') = 'completed' AND `+providerCheckpoint+`
			ORDER BY sequence DESC LIMIT 1
		), 0), latest.native_window FROM session LEFT JOIN latest ON TRUE WHERE session.id = ?1`,
			sessionID, boundary.local, boundary.provider, boundary.model, before).
			Scan(&checkpoint, &keepID, &latestProviderCheckpoint, &native)
		if errors.Is(err, sql.ErrNoRows) {
			return ContextWindow{}, ErrSessionNotFound
		}
		if err != nil {
			return ContextWindow{}, err
		}
		if !native.Valid {
			break
		}
		replay, err = DecodeModelMessages([]byte(native.String), checkpointProvider)
		if err == nil {
			break
		}
		before = checkpoint
	}
	entries, err := ListInTx(ctx, tx, sessionID, Filter{Order: "asc", fromSequence: checkpoint,
		retireInstructions: true, minSystemPosition: latestProviderCheckpoint})
	if err != nil {
		return ContextWindow{}, err
	}
	window := ContextWindow{Entries: entries, Native: replay}
	if strings.HasPrefix(keepID, "msg_") {
		var first int64
		err := tx.QueryRowContext(ctx, `SELECT sequence FROM session_transcript WHERE session_id = ? AND id = ?`, sessionID, keepID).Scan(&first)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ContextWindow{}, err
		}
		if err == nil {
			window.Kept, err = ListInTx(ctx, tx, sessionID, Filter{Order: "asc", fromSequence: first, beforeSequence: checkpoint})
			if err != nil {
				return ContextWindow{}, err
			}
		}
	}
	return window, nil
}
