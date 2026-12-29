package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
)

// V2SavedPermission is a project-wide grant given by an Always reply.
type V2SavedPermission struct {
	ID        string                `json:"id"`
	ProjectID string                `json:"projectID"`
	Action    string                `json:"action"`
	Resource  string                `json:"resource"`
	Time      V2SavedPermissionTime `json:"time"`
}

// V2SavedPermissionTime holds the grant’s creation and last update timestamps.
type V2SavedPermissionTime struct {
	Created int64 `json:"created"`
	Updated int64 `json:"updated"`
}

// V2SavedPermissionConflict describes the action and resource a patch duplicates.
type V2SavedPermissionConflict struct {
	Action   string
	Resource string
}

func (err *V2SavedPermissionConflict) Error() string {
	return fmt.Sprintf("A saved permission already allows %s for %s", err.Action, err.Resource)
}

const v2SavedPermissionColumns = "id, project_id, action, resource, time_created, time_updated"

func scanV2SavedPermission(row scanner) (V2SavedPermission, error) {
	var result V2SavedPermission
	err := row.Scan(&result.ID, &result.ProjectID, &result.Action, &result.Resource, &result.Time.Created, &result.Time.Updated)
	return result, err
}

// ListV2SavedPermissions returns the project's grants in insertion order.
// An empty project filter includes every project, matching the released API.
func (s *Store) ListV2SavedPermissions(ctx context.Context, projectID string) ([]V2SavedPermission, error) {
	query := "SELECT " + v2SavedPermissionColumns + " FROM v2_permission_saved"
	var args []any
	if projectID != "" {
		query += " WHERE project_id = ?"
		args = append(args, projectID)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY rowid", args...)
	if err != nil {
		return nil, fmt.Errorf("list V2 saved permissions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	grants := []V2SavedPermission{}
	for rows.Next() {
		grant, err := scanV2SavedPermission(rows)
		if err != nil {
			return nil, fmt.Errorf("read V2 saved permission: %w", err)
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

// AddV2SavedPermissions commits the resources together and leaves an existing grant intact.
func (s *Store) AddV2SavedPermissions(ctx context.Context, projectID, action string, resources []string) error {
	if len(resources) == 0 {
		return nil
	}
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	for _, resource := range resources {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_permission_saved (id, project_id, action, resource, time_created, time_updated)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(project_id, action, resource) DO NOTHING`,
			id.Ascending(id.Prefix("psv")), projectID, action, resource, now, now); err != nil {
			return fmt.Errorf("save V2 permission: %w", err)
		}
	}
	return tx.Commit()
}

// UpdateV2SavedPermission preserves omitted fields and rejects a duplicate grant.
func (s *Store) UpdateV2SavedPermission(ctx context.Context, id string, action, resource *string) (V2SavedPermission, error) {
	tx, err := s.beginV2Mutation(ctx)
	if err != nil {
		return V2SavedPermission{}, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanV2SavedPermission(tx.QueryRowContext(ctx,
		"SELECT "+v2SavedPermissionColumns+" FROM v2_permission_saved WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return V2SavedPermission{}, ErrNotFound
	}
	if err != nil {
		return V2SavedPermission{}, fmt.Errorf("read V2 saved permission: %w", err)
	}
	if action != nil {
		current.Action = *action
	}
	if resource != nil {
		current.Resource = *resource
	}
	current.Time.Updated = time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `
		UPDATE OR IGNORE v2_permission_saved SET action = ?, resource = ?, time_updated = ?
		WHERE id = ?`, current.Action, current.Resource, current.Time.Updated, id)
	if err != nil {
		return V2SavedPermission{}, fmt.Errorf("update V2 saved permission: %w", err)
	}
	matches, err := result.RowsAffected()
	if err != nil {
		return V2SavedPermission{}, err
	}
	if matches == 0 {
		return V2SavedPermission{}, &V2SavedPermissionConflict{Action: current.Action, Resource: current.Resource}
	}
	if err := tx.Commit(); err != nil {
		return V2SavedPermission{}, err
	}
	return current, nil
}

// RemoveV2SavedPermission deletes a grant and succeeds if it is already absent.
func (s *Store) RemoveV2SavedPermission(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM v2_permission_saved WHERE id = ?", id)
	return err
}
