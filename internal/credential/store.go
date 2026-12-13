// Package credential stores the credentials selected by native V2 integrations.
package credential

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/storage"
)

// ErrExists reports a duplicate credential ID.
var ErrExists = errors.New("credential already exists")

// Entry is a persisted credential and its selection state.
type Entry struct {
	ID            string          `json:"id"`
	IntegrationID string          `json:"integrationID"`
	Label         string          `json:"label"`
	Value         json.RawMessage `json:"value"`
	Active        bool            `json:"active"`
}

// Change describes the volatile notifications to send after a mutation commits.
type Change struct {
	IntegrationID string
	UpdatedID     *string
	Switched      bool
	SelectedID    *string
}

// Store persists credentials in the daemon's private database.
type Store struct {
	db   *storage.DB
	path string
}

// NewStore uses the daemon's open database.
func NewStore(db *storage.DB, path string) *Store { return &Store{db: db, path: path} }

// List returns all credentials, with each integration's selected record last.
func (s *Store) List(ctx context.Context) ([]Entry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, integration_id, label, value, COALESCE(active, 1)
		FROM v2_credential ORDER BY active, time_created, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	entries := []Entry{}
	for rows.Next() {
		var entry Entry
		var value string
		if err := rows.Scan(&entry.ID, &entry.IntegrationID, &entry.Label, &value, &entry.Active); err != nil {
			return nil, err
		}
		entry.Value = json.RawMessage(value)
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// Active returns the selected entry, or nil when the integration has no credentials.
func (s *Store) Active(ctx context.Context, integration string) (*Entry, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, integration_id, label, value, COALESCE(active, 1)
		FROM v2_credential WHERE integration_id = ? AND active IS NOT 0`, integration)
	return scanEntry(row)
}

// Get returns a credential by ID, independent of selection.
func (s *Store) Get(ctx context.Context, id string) (*Entry, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, integration_id, label, value, COALESCE(active, 1)
		FROM v2_credential WHERE id = ?`, id)
	return scanEntry(row)
}

func scanEntry(row *sql.Row) (*Entry, error) {
	var entry Entry
	var value string
	err := row.Scan(&entry.ID, &entry.IntegrationID, &entry.Label, &value, &entry.Active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entry.Value = json.RawMessage(value)
	return &entry, nil
}

// ActiveIntegrations returns the integrations with selected credentials.
func (s *Store) ActiveIntegrations(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT integration_id FROM v2_credential WHERE active IS NOT 0`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	active := make(map[string]bool)
	for rows.Next() {
		var integration string
		if err := rows.Scan(&integration); err != nil {
			return nil, err
		}
		active[integration] = true
	}
	return active, rows.Err()
}

// Create saves a credential, selecting it when requested or when it is the first.
func (s *Store) Create(ctx context.Context, entry Entry, activate bool) (Entry, Change, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Entry{}, Change{}, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO v2_credential (id, integration_id, label, value, active, time_created) VALUES (?, ?, ?, ?, 0, ?)
		ON CONFLICT(id) DO NOTHING`, entry.ID, entry.IntegrationID, entry.Label, string(entry.Value), time.Now().UnixMilli())
	if err != nil {
		return Entry{}, Change{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return Entry{}, Change{}, err
	}
	if count == 0 {
		return Entry{}, Change{}, ErrExists
	}
	var selected string
	var active sql.NullBool
	err = tx.QueryRowContext(ctx, `SELECT id, active FROM v2_credential WHERE integration_id = ? AND active IS NOT 0`,
		entry.IntegrationID).Scan(&selected, &active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Entry{}, Change{}, err
	}
	entry.Active = activate || errors.Is(err, sql.ErrNoRows)
	change := Change{IntegrationID: entry.IntegrationID, UpdatedID: &entry.ID, Switched: entry.Active}
	if entry.Active {
		if err := selectCredential(ctx, tx, entry.IntegrationID, entry.ID); err != nil {
			return Entry{}, Change{}, err
		}
		change.SelectedID = &entry.ID
	} else if !active.Valid {
		// An imported V1 row sorts before explicit selections until another login is added.
		if err := selectCredential(ctx, tx, entry.IntegrationID, selected); err != nil {
			return Entry{}, Change{}, err
		}
	}
	return entry, change, tx.Commit()
}

// Rename replaces the label of an existing credential.
func (s *Store) Rename(ctx context.Context, id, label string) (Change, error) {
	change := Change{UpdatedID: &id}
	err := s.db.QueryRowContext(ctx, `UPDATE v2_credential SET label = ? WHERE id = ? AND label <> ? RETURNING integration_id`,
		label, id, label).Scan(&change.IntegrationID)
	if errors.Is(err, sql.ErrNoRows) {
		return Change{}, nil
	}
	return change, err
}

// Activate selects the credential for its integration.
func (s *Store) Activate(ctx context.Context, id string) (Change, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Change{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Acquire the SQLite writer lock before inspecting the current selection.
	var integration string
	err = tx.QueryRowContext(ctx, `UPDATE v2_credential SET active = 0 WHERE id = ? AND active = 0 RETURNING integration_id`,
		id).Scan(&integration)
	if errors.Is(err, sql.ErrNoRows) {
		return Change{}, nil
	}
	if err != nil {
		return Change{}, err
	}
	if err := selectCredential(ctx, tx, integration, id); err != nil {
		return Change{}, err
	}
	return Change{IntegrationID: integration, Switched: true, SelectedID: &id}, tx.Commit()
}

// Remove deletes the credential and selects its newest replacement when needed.
func (s *Store) Remove(ctx context.Context, id string) (Change, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Change{}, err
	}
	defer func() { _ = tx.Rollback() }()
	change := Change{UpdatedID: &id}
	err = tx.QueryRowContext(ctx, `DELETE FROM v2_credential WHERE id = ? RETURNING integration_id, COALESCE(active, 1)`,
		id).Scan(&change.IntegrationID, &change.Switched)
	if errors.Is(err, sql.ErrNoRows) {
		return Change{}, nil
	}
	if err != nil {
		return Change{}, err
	}
	if change.Switched {
		var replacement string
		err := tx.QueryRowContext(ctx, `UPDATE v2_credential SET active = 1 WHERE id = (
			SELECT id FROM v2_credential WHERE integration_id = ? ORDER BY time_created DESC, id DESC LIMIT 1)
			RETURNING id`, change.IntegrationID).Scan(&replacement)
		if err == nil {
			change.SelectedID = &replacement
		} else if !errors.Is(err, sql.ErrNoRows) {
			return Change{}, err
		}
	}
	return change, tx.Commit()
}

func selectCredential(ctx context.Context, tx *sql.Tx, integration, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE v2_credential SET active = 0 WHERE integration_id = ? AND active IS NOT 0`, integration); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE v2_credential SET active = 1 WHERE id = ?`, id)
	return err
}

// NewID creates an ID in the native credential namespace.
func NewID() string { return id.Ascending("cred") }
