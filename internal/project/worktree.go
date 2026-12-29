package project

import (
	"context"
	"database/sql"
	"errors"
)

// NotFoundError identifies a project that has not been resolved in the catalog.
type NotFoundError struct {
	ProjectID string
}

func (err *NotFoundError) Error() string { return "Project not found: " + err.ProjectID }

// Get returns a project from the persisted V2 catalog.
func (c *Catalog) Get(ctx context.Context, id string) (Info, error) {
	info, err := scanInfo(c.db.QueryRowContext(ctx, selectProjects+` WHERE c.project_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Info{}, &NotFoundError{ProjectID: id}
	}
	return info, err
}

// Checkout identifies a project checkout and its optional worktree strategy.
type Checkout struct {
	Directory string `json:"directory"`
	Strategy  string `json:"strategy,omitempty"`
}

// Worktrees returns recorded checkouts, newest first with the canonical checkout last.
func (c *Catalog) Worktrees(ctx context.Context, id string) ([]Checkout, error) {
	rows, err := c.db.QueryContext(ctx, `
		SELECT checkout.directory, COALESCE(checkout.strategy, '')
		FROM project_catalog AS catalog LEFT JOIN project_checkout AS checkout
			ON checkout.project_id = catalog.project_id
		WHERE catalog.project_id = ?
		ORDER BY checkout.directory = catalog.canonical, checkout.rowid DESC`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	found := false
	checkouts := []Checkout{}
	for rows.Next() {
		found = true
		var directory sql.NullString
		var strategy string
		if err := rows.Scan(&directory, &strategy); err != nil {
			return nil, err
		}
		if directory.Valid {
			checkouts = append(checkouts, Checkout{Directory: directory.String, Strategy: strategy})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, &NotFoundError{ProjectID: id}
	}
	return checkouts, nil
}

// SaveWorktree records a checkout created by the selected strategy.
func (c *Catalog) SaveWorktree(ctx context.Context, id string, checkout Checkout) error {
	_, err := c.db.ExecContext(ctx, `INSERT INTO project_checkout (project_id, directory, strategy)
		VALUES (?, ?, NULLIF(?, '')) ON CONFLICT(project_id, directory) DO UPDATE SET strategy = excluded.strategy`,
		id, checkout.Directory, checkout.Strategy)
	return err
}

// RemoveWorktree forgets a removed checkout and reports whether inventory changed.
func (c *Catalog) RemoveWorktree(ctx context.Context, id, directory string) (bool, error) {
	result, err := c.db.ExecContext(ctx, `DELETE FROM project_checkout WHERE project_id = ? AND directory = ?`, id, directory)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

// ReconcileWorktrees registers discoveries and prunes missing rows in one transaction.
func (c *Catalog) ReconcileWorktrees(ctx context.Context, id string, found []Checkout, missing []string) (bool, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	changed := false
	for _, checkout := range found {
		result, err := tx.ExecContext(ctx, `INSERT INTO project_checkout (project_id, directory, strategy)
			VALUES (?, ?, NULLIF(?, '')) ON CONFLICT(project_id, directory) DO UPDATE SET strategy = excluded.strategy
			WHERE project_checkout.strategy IS NULL AND excluded.strategy IS NOT NULL`, id, checkout.Directory, checkout.Strategy)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		changed = changed || count > 0
	}
	for _, directory := range missing {
		result, err := tx.ExecContext(ctx, `DELETE FROM project_checkout WHERE project_id = ? AND directory = ?`, id, directory)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		changed = changed || count > 0
	}
	return changed, tx.Commit()
}
