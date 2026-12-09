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
	return s.writeV2(ctx, row, nil, false, nil, project.Discovered{})
}

// CreateV2At saves a native session and its resolved project together.
func (s *Store) CreateV2At(ctx context.Context, row ReadRow, catalog *project.Catalog, found project.Discovered) (ReadRow, error) {
	return s.writeV2(ctx, row, nil, false, catalog, found)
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
	return s.writeV2(ctx, row, records, true, nil, project.Discovered{})
}

// ImportV2At saves a native session, its transcript and its resolved project together.
func (s *Store) ImportV2At(ctx context.Context, row ReadRow, records []json.RawMessage, catalog *project.Catalog, found project.Discovered) (ReadRow, error) {
	return s.writeV2(ctx, row, records, true, catalog, found)
}

func (s *Store) writeV2(ctx context.Context, row ReadRow, records []json.RawMessage, importing bool, catalog *project.Catalog, found project.Discovered) (ReadRow, error) {
	if catalog != nil {
		row.ProjectID = found.ID
		var saved ReadRow
		err := catalog.WithDiscovery(ctx, found, func(tx *sql.Tx, discover func() error) error {
			var err error
			saved, err = s.saveV2(ctx, tx, row, records, importing, discover)
			return err
		})
		if err != nil {
			return ReadRow{}, err
		}
		return saved, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReadRow{}, err
	}
	defer func() { _ = tx.Rollback() }()
	saved, err := s.saveV2(ctx, tx, row, records, importing, nil)
	if err != nil {
		return ReadRow{}, err
	}
	if err := tx.Commit(); err != nil {
		return ReadRow{}, err
	}
	return saved, nil
}

func (s *Store) saveV2(ctx context.Context, tx *sql.Tx, row ReadRow, records []json.RawMessage, importing bool, discover func() error) (ReadRow, error) {
	// Acquire SQLite's writer lock before the conflict checks. A deferred
	// transaction that reads first can fail to upgrade after a concurrent commit.
	if _, err := tx.ExecContext(ctx, "UPDATE session SET id = id WHERE 0"); err != nil {
		return ReadRow{}, fmt.Errorf("lock V2 session writes: %w", err)
	}
	exists, err := checkV2Write(ctx, tx, row.ID, row.ParentID, records, importing)
	if err != nil {
		return ReadRow{}, err
	}
	if exists {
		return scanV2(tx.QueryRowContext(ctx, selectV2Columns+" WHERE session.id = ?", row.ID))
	}
	if discover != nil {
		if err := discover(); err != nil {
			return ReadRow{}, err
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
		return ReadRow{}, fmt.Errorf("insert V2 session: %w", err)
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
		return ReadRow{}, fmt.Errorf("insert V2 session fields: %w", err)
	}
	if err := transcript.AppendNativeBatch(ctx, tx, row.ID, records); err != nil {
		if errors.Is(err, transcript.ErrNativeRecordExists) {
			return ReadRow{}, nativeMessageConflict(row.ID)
		}
		return ReadRow{}, err
	}
	return scanV2(tx.QueryRowContext(ctx, selectV2Columns+" WHERE session.id = ?", row.ID))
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
