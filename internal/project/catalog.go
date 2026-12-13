// Package project persists projects resolved by the native V2 location API.
package project

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/storage"
)

const activateInterval = time.Minute

// Discovered describes a successfully resolved local project.
type Discovered struct {
	ID        string
	Directory string
	Canonical string
	VCS       string
}

// Info is a native V2 catalog entry.
type Info struct {
	ID        string    `json:"id"`
	Canonical string    `json:"canonical"`
	VCS       *string   `json:"vcs,omitempty"`
	Name      *string   `json:"name,omitempty"`
	Icon      *Icon     `json:"icon,omitempty"`
	Commands  *Commands `json:"commands,omitempty"`
	Time      Time      `json:"time"`
	Sandboxes []string  `json:"sandboxes"`
}

// Icon contains user-selected project appearance.
type Icon struct {
	Override *string `json:"override,omitempty"`
	Color    *string `json:"color,omitempty"`
}

// Commands contains the scripts configured for a project.
type Commands struct {
	Start *string `json:"start,omitempty"`
}

// Time holds milliseconds since the Unix epoch.
type Time struct {
	Created  int64  `json:"created"`
	Updated  int64  `json:"updated"`
	Active   int64  `json:"active"`
	Archived *int64 `json:"archived,omitempty"`
}

// Catalog stores the projects discovered through the V2 listener.
type Catalog struct {
	db  *storage.DB
	now func() time.Time

	mu        sync.Mutex
	activated map[string]time.Time
}

// NewCatalog constructs a catalog for the daemon's open database.
func NewCatalog(db *storage.DB) *Catalog {
	return &Catalog{db: db, now: time.Now, activated: make(map[string]time.Time)}
}

// IncludeLegacyProjects makes V1 projects visible on the V2 listener. Repeating
// it at startup picks up projects created while running a V1 binary again.
func (c *Catalog) IncludeLegacyProjects(ctx context.Context) error {
	_, err := c.db.ExecContext(ctx, `
		INSERT INTO project_catalog (project_id, canonical, time_created, time_updated, time_active)
		SELECT p.id, p.worktree, p.time_created, p.time_updated, p.time_updated
		FROM project AS p
		WHERE NOT EXISTS (SELECT 1 FROM project_catalog AS c WHERE c.project_id = p.id)`)
	return err
}

// Discover records a resolved project and checkout and returns the changed project, if any.
func (c *Catalog) Discover(ctx context.Context, found Discovered) (*Info, error) {
	var changedProject *Info
	if err := c.WithDiscovery(ctx, found, func(tx *sql.Tx, discover func() (bool, error)) error {
		changed, err := discover()
		if err != nil || !changed {
			return err
		}
		info, err := scanInfo(tx.QueryRowContext(ctx, selectProjects+` WHERE c.project_id = ?`, found.ID))
		changedProject = &info
		return err
	}); err != nil {
		return nil, err
	}
	return changedProject, nil
}

// RecordInitializedVCS records the project and reports if its checkout is new.
func (c *Catalog) RecordInitializedVCS(ctx context.Context, found Discovered) (bool, error) {
	var exists bool
	err := c.WithDiscovery(ctx, found, func(tx *sql.Tx, discover func() (bool, error)) error {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM project_checkout WHERE project_id = ? AND directory = ?)`,
			found.ID, found.Directory).Scan(&exists); err != nil {
			return err
		}
		_, err := discover()
		return err
	})
	return !exists && err == nil, err
}

// WithDiscovery runs write in a catalog-owned transaction. Calling discover
// records the resolved project in that transaction after any caller checks.
// The catalog tracks activity only once the entire transaction commits.
func (c *Catalog) WithDiscovery(ctx context.Context, found Discovered, write func(tx *sql.Tx, discover func() (bool, error)) error) error {
	// Both discovery entry points take the catalog mutex before acquiring a
	// connection. Callers use the provided transaction for all database work.
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	last, seen := c.activated[found.ID]
	activate := !seen || now.Sub(last) >= activateInterval
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin discovery for project %q: %w", found.ID, err)
	}
	defer func() { _ = tx.Rollback() }()
	discovered := false
	discover := func() (bool, error) {
		changed, err := recordDiscovery(ctx, tx, found, now.UnixMilli(), activate)
		if err != nil {
			return false, fmt.Errorf("discover project %q: %w", found.ID, err)
		}
		discovered = true
		return changed, nil
	}
	if err := write(tx, discover); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit discovery for project %q: %w", found.ID, err)
	}
	if discovered && activate {
		c.activated[found.ID] = now
	}
	return nil
}

func recordDiscovery(ctx context.Context, tx *sql.Tx, found Discovered, now int64, activate bool) (bool, error) {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO project (id, worktree, time_created, time_updated)
		VALUES (?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		found.ID, found.Canonical, now, now); err != nil {
		return false, err
	}

	var canonical string
	err := tx.QueryRowContext(ctx, `SELECT canonical FROM project_catalog WHERE project_id = ?`, found.ID).Scan(&canonical)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		canonical = found.Canonical
	case err != nil:
		return false, err
	case canonical != found.Canonical:
		// Keep a live main clone. Treat unreadable paths as present.
		if _, err := os.Stat(canonical); errors.Is(err, fs.ErrNotExist) {
			canonical = found.Canonical
		}
	}

	result, err := tx.ExecContext(ctx, `
		INSERT INTO project_catalog (project_id, canonical, vcs, time_created, time_updated, time_active)
		VALUES (?, ?, NULLIF(?, ''), ?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET
			canonical = excluded.canonical,
			vcs = excluded.vcs,
			time_updated = CASE
				WHEN project_catalog.canonical <> excluded.canonical OR project_catalog.vcs IS NOT excluded.vcs
				THEN excluded.time_updated ELSE project_catalog.time_updated END,
			time_active = CASE WHEN ? THEN excluded.time_active ELSE project_catalog.time_active END,
			time_archived = NULL
		WHERE project_catalog.canonical <> excluded.canonical
			OR project_catalog.vcs IS NOT excluded.vcs
			OR project_catalog.time_archived IS NOT NULL
			OR ?`,
		found.ID, canonical, found.VCS, now, now, now, activate, activate)
	if err != nil {
		return false, err
	}

	if found.VCS != "" {
		if err := recordCheckout(ctx, tx, found.ID, found.Canonical, ""); err != nil {
			return false, err
		}
		if found.Directory != found.Canonical {
			var strategy string
			if found.VCS == "git" {
				strategy = found.VCS
			}
			if err := recordCheckout(ctx, tx, found.ID, found.Directory, strategy); err != nil {
				return false, err
			}
		}
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func recordCheckout(ctx context.Context, tx *sql.Tx, id, directory, strategy string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO project_checkout (project_id, directory, strategy) VALUES (?, ?, NULLIF(?, ''))
		ON CONFLICT(project_id, directory) DO NOTHING`, id, directory, strategy)
	return err
}

const selectProjects = `
	SELECT p.id, c.canonical, c.vcs, p.name,
	       c.time_created, c.time_updated, c.time_active, c.time_archived, c.sandboxes,
	       s.icon_override, s.icon_color, s.start_command
	FROM project_catalog AS c JOIN project AS p ON p.id = c.project_id
	LEFT JOIN project_settings AS s ON s.project_id = c.project_id`

// List returns the persisted V2 projects, most recently active first.
func (c *Catalog) List(ctx context.Context, includeArchived bool) ([]Info, error) {
	const orderByActivity = ` ORDER BY c.time_active DESC, c.project_id ASC`

	query := selectProjects + orderByActivity
	if !includeArchived {
		query = selectProjects + ` WHERE c.time_archived IS NULL` + orderByActivity
	}
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	projects := []Info{}
	for rows.Next() {
		info, err := scanInfo(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, info)
	}
	return projects, rows.Err()
}

func scanInfo(row interface{ Scan(...any) error }) (Info, error) {
	var info Info
	var icon Icon
	var commands Commands
	var sandboxes []byte
	if err := row.Scan(&info.ID, &info.Canonical, &info.VCS, &info.Name,
		&info.Time.Created, &info.Time.Updated, &info.Time.Active, &info.Time.Archived, &sandboxes,
		&icon.Override, &icon.Color, &commands.Start); err != nil {
		return Info{}, err
	}
	if icon.Override != nil || icon.Color != nil {
		info.Icon = &icon
	}
	if commands.Start != nil {
		info.Commands = &commands
	}
	if err := json.Unmarshal(sandboxes, &info.Sandboxes); err != nil {
		return Info{}, fmt.Errorf("read project %q sandboxes: %w", info.ID, err)
	}
	if info.Sandboxes == nil {
		info.Sandboxes = []string{}
	}
	return info, nil
}
