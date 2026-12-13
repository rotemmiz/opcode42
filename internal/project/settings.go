package project

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
)

// Settings is a partial update. A present empty name, icon value, or command
// clears that field, while omitted settings keep their stored values.
type Settings struct {
	Canonical *string  `json:"canonical"`
	Name      *string  `json:"name"`
	Icon      Icon     `json:"icon"`
	Commands  Commands `json:"commands"`
}

// Update applies settings to the native catalog and the shared project row.
func (c *Catalog) Update(ctx context.Context, id string, settings Settings) (Info, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = tx.Rollback() }()
	now := c.now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE project_catalog SET
		canonical = COALESCE(?, canonical), time_updated = ? WHERE project_id = ?`, settings.Canonical, now, id)
	if err != nil {
		return Info{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return Info{}, err
	}
	if count == 0 {
		return Info{}, &NotFoundError{ProjectID: id}
	}
	if settings.Canonical != nil && !filepath.IsAbs(*settings.Canonical) {
		return Info{}, errors.New("project canonical directory must be absolute")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE project SET worktree = COALESCE(@canonical, worktree),
		name = CASE WHEN @name IS NULL THEN name ELSE NULLIF(@name, '') END, time_updated = @updated WHERE id = @id`,
		sql.Named("id", id), sql.Named("canonical", settings.Canonical), sql.Named("name", settings.Name), sql.Named("updated", now)); err != nil {
		return Info{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_settings (project_id, icon_override, icon_color, start_command)
		SELECT @id, NULLIF(@override, ''), NULLIF(@color, ''), NULLIF(@command, '')
		WHERE @override IS NOT NULL OR @color IS NOT NULL OR @command IS NOT NULL
		ON CONFLICT(project_id) DO UPDATE SET
			icon_override = CASE WHEN @override IS NULL THEN icon_override ELSE excluded.icon_override END,
			icon_color = CASE WHEN @color IS NULL THEN icon_color ELSE excluded.icon_color END,
			start_command = CASE WHEN @command IS NULL THEN start_command ELSE excluded.start_command END`,
		sql.Named("id", id), sql.Named("override", settings.Icon.Override), sql.Named("color", settings.Icon.Color),
		sql.Named("command", settings.Commands.Start)); err != nil {
		return Info{}, err
	}
	info, err := scanInfo(tx.QueryRowContext(ctx, selectProjects+` WHERE c.project_id = ?`, id))
	if err != nil {
		return Info{}, err
	}
	return info, tx.Commit()
}
