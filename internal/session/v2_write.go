package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

// NativeConflictError describes a session or transcript ID collision on import.
type NativeConflictError struct {
	Resource string
	Message  string
}

func (e *NativeConflictError) Error() string { return e.Message }

// NativeParentNotFoundError identifies a missing parent for a new V2 session.
type NativeParentNotFoundError struct{ ID string }

func (e *NativeParentNotFoundError) Error() string { return "Session not found: " + e.ID }

// CreateV2 saves a native session at an already resolved project location.
// A repeated ID returns the original session, including a legacy session.
func (s *Store) CreateV2(ctx context.Context, row ReadRow) (ReadRow, error) {
	saved, _, err := s.writeV2(ctx, row, nil, false, nil, project.Discovered{}, nil)
	return saved, err
}

// CreateV2At saves a native session and its resolved project together.
// It reports whether it inserted a session or returned an existing one.
func (s *Store) CreateV2At(ctx context.Context, row ReadRow, catalog *project.Catalog, found project.Discovered) (ReadRow, bool, error) {
	return s.writeV2(ctx, row, nil, false, catalog, found, nil)
}

// CheckImport checks conflicts and parent existence in one read snapshot before
// workspace discovery. ImportV2 independently checks before committing its writes.
func (s *Store) CheckImport(ctx context.Context, sessionID, parentID string, records []json.RawMessage) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkV2Write(ctx, tx, sessionID, parentID, records, true); err != nil {
		return err
	}
	return tx.Commit()
}

// ImportV2 saves a native session and its transcript in one transaction.
// The supplied records are already normalized and validated by the caller.
func (s *Store) ImportV2(ctx context.Context, row ReadRow, records []json.RawMessage) (ReadRow, error) {
	saved, _, err := s.writeV2(ctx, row, records, true, nil, project.Discovered{}, nil)
	return saved, err
}

// ImportV2At saves a native session, its transcript and its resolved project together.
func (s *Store) ImportV2At(ctx context.Context, row ReadRow, records []json.RawMessage, catalog *project.Catalog, found project.Discovered) (ReadRow, error) {
	return s.importV2At(ctx, row, records, catalog, found, nil)
}

// ImportV1Export saves the prepared V2 session and advances its source journal atomically.
func (s *Store) ImportV1Export(ctx context.Context, row ReadRow, records []json.RawMessage, catalog *project.Catalog,
	found project.Discovered, checkpoint V1ExportCheckpoint, nextOffset int64,
) (ReadRow, error) {
	return s.importV2At(ctx, row, records, catalog, found, func(tx *sql.Tx) error {
		return checkpoint.advance(ctx, tx, nextOffset)
	})
}

func (s *Store) importV2At(ctx context.Context, row ReadRow, records []json.RawMessage, catalog *project.Catalog,
	found project.Discovered, checkpoint func(*sql.Tx) error,
) (ReadRow, error) {
	saved, _, err := s.writeV2(ctx, row, records, true, catalog, found, checkpoint)
	return saved, err
}

func (s *Store) writeV2(ctx context.Context, row ReadRow, records []json.RawMessage, importing bool, catalog *project.Catalog,
	found project.Discovered, checkpoint func(*sql.Tx) error,
) (ReadRow, bool, error) {
	if catalog != nil {
		row.ProjectID = found.ID
		var saved ReadRow
		var inserted bool
		err := catalog.WithDiscovery(ctx, found, func(tx *sql.Tx, discover func() (bool, error)) error {
			if checkpoint != nil {
				if err := checkpoint(tx); err != nil {
					return err
				}
			}
			var err error
			saved, inserted, err = s.saveV2(ctx, tx, row, records, importing, discover)
			return err
		})
		if err != nil {
			return ReadRow{}, false, err
		}
		return saved, inserted, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReadRow{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	saved, inserted, err := s.saveV2(ctx, tx, row, records, importing, nil)
	if err != nil {
		return ReadRow{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return ReadRow{}, false, err
	}
	return saved, inserted, nil
}

func (s *Store) saveV2(ctx context.Context, tx *sql.Tx, row ReadRow, records []json.RawMessage, importing bool, discover func() (bool, error)) (ReadRow, bool, error) {
	// Acquire SQLite's writer lock before the conflict checks. A deferred
	// transaction that reads first can fail to upgrade after a concurrent commit.
	if _, err := tx.ExecContext(ctx, "UPDATE session SET id = id WHERE 0"); err != nil {
		return ReadRow{}, false, fmt.Errorf("lock V2 session writes: %w", err)
	}
	exists, err := checkV2Write(ctx, tx, row.ID, row.ParentID, records, importing)
	if err != nil {
		return ReadRow{}, false, err
	}
	if exists {
		saved, err := scanV2(tx.QueryRowContext(ctx, selectV2Columns+" WHERE session.id = ?", row.ID))
		return saved, false, err
	}
	if discover != nil {
		if _, err := discover(); err != nil {
			return ReadRow{}, false, err
		}
	}

	if row.Slug == "" {
		row.Slug = randomSlug()
	}
	if row.Version == "" {
		row.Version = s.CompatVersion
	}
	native := row.Native
	if native == nil {
		native = &NativeFields{}
	}
	if native.Created != nil {
		row.Time.Created = legacyMillis(*native.Created)
	}
	if native.Archived != nil {
		row.Time.Archived = new(legacyMillis(*native.Archived))
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session
		(id, project_id, slug, directory, path, parent_id, title, version,
		 cost, tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, tokens_cache_write,
		 time_created, time_updated, time_archived, agent, model_id, provider_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.ID, row.ProjectID, row.Slug, row.Directory, nullString(row.Path), nullString(row.ParentID), row.Title, row.Version,
		row.Cost, row.Tokens.Input, row.Tokens.Output, row.Tokens.Reasoning, row.Tokens.Cache.Read, row.Tokens.Cache.Write,
		row.Time.Created, row.Time.Updated, row.Time.Archived, optionalString(row.Agent, row.HasAgent),
		optionalString(row.ModelID, row.HasModel), optionalString(row.ProviderID, row.HasModel),
	); err != nil {
		return ReadRow{}, false, fmt.Errorf("insert V2 session: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO session_v2_fields
		(session_id, title_present, model_variant, metadata, permissions, outcome,
		 time_created, time_busy, time_idle, time_viewed, time_archived)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.ID, native.TitlePresent, native.Variant, nullString(string(native.Metadata)), nullString(string(native.Permissions)),
		native.Outcome,
		native.Created, native.Busy, native.Idle, native.Viewed, native.Archived)
	if err != nil {
		return ReadRow{}, false, fmt.Errorf("insert V2 session fields: %w", err)
	}
	if native.Fork != nil {
		fork, err := json.Marshal(native.Fork)
		if err != nil {
			return ReadRow{}, false, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO session_v2_fork (session_id, fork) VALUES (?, ?)", row.ID, string(fork)); err != nil {
			return ReadRow{}, false, fmt.Errorf("insert V2 fork lineage: %w", err)
		}
	}
	for index, record := range records {
		if err := transcript.AppendNativeEvent(ctx, tx, row.ID, record, int64(index)+1); err != nil {
			if errors.Is(err, transcript.ErrNativeRecordExists) {
				return ReadRow{}, false, nativeMessageConflict(row.ID)
			}
			return ReadRow{}, false, err
		}
	}
	if len(records) > 0 {
		if err := recordV2Sequence(ctx, tx, row.ID, int64(len(records))); err != nil {
			return ReadRow{}, false, err
		}
	}
	saved, err := scanV2(tx.QueryRowContext(ctx, selectV2Columns+" WHERE session.id = ?", row.ID))
	return saved, err == nil, err
}

func checkV2Write(ctx context.Context, tx *sql.Tx, sessionID, parentID string, records []json.RawMessage, importing bool) (bool, error) {
	const sessionExists = "SELECT EXISTS (SELECT 1 FROM session WHERE id = ?)"
	var exists bool
	if err := tx.QueryRowContext(ctx, sessionExists, sessionID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		if importing {
			return false, nativeSessionConflict(sessionID)
		}
		return true, nil
	}
	if importing {
		if err := transcript.CheckNativeBatch(ctx, tx, records); err != nil {
			if errors.Is(err, transcript.ErrNativeRecordExists) {
				return false, nativeMessageConflict(sessionID)
			}
			return false, err
		}
	}
	if parentID != "" {
		var parentExists bool
		if err := tx.QueryRowContext(ctx, sessionExists, parentID).Scan(&parentExists); err != nil {
			return false, err
		}
		if !parentExists {
			return false, &NativeParentNotFoundError{ID: parentID}
		}
	}
	return false, nil
}

func nativeSessionConflict(id string) *NativeConflictError {
	return &NativeConflictError{Resource: id, Message: "Session already exists: " + id}
}

func nativeMessageConflict(id string) *NativeConflictError {
	return &NativeConflictError{Resource: id, Message: "Session messages already exist: " + id}
}

func optionalString(value string, present bool) any {
	if present {
		return value
	}
	return nil
}

// Keep the shared timestamp columns readable by V1's integer scanner.
func legacyMillis(value float64) int64 {
	switch {
	case value >= math.MaxInt64:
		return math.MaxInt64
	case value <= math.MinInt64:
		return math.MinInt64
	default:
		return int64(value)
	}
}
