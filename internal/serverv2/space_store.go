package serverv2

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
)

const (
	spaceTombstoneLimit = 10000
	spacePurgeInterval  = 64
)

type spaceRow struct {
	key      string
	value    sql.NullString
	revision int64
}

func (routes *spaceRoutes) commit(ctx context.Context, changes []spaceChange) ([]spaceHead, error) {
	routes.mu.Lock()
	defer routes.mu.Unlock()
	tx, err := routes.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	heads := make([]spaceHead, 0)
	index := make(map[string]int)
	deletes := make(map[string]int)
	writes := make([]spaceEvent, 0, len(changes))
	for _, change := range changes {
		position, seen := index[change.Space]
		if !seen {
			position = len(heads)
			index[change.Space] = position
			heads = append(heads, spaceHead{Space: change.Space})
		}
		revision, err := writeSpaceChange(ctx, tx, change)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		heads[position].Revision = revision
		writes = append(writes, spaceEvent{Space: change.Space, Revision: revision, Key: change.Key, Value: change.Value})
		if change.Value == nil {
			if count, seen := deletes[change.Space]; seen {
				deletes[change.Space] = count + 1
			} else if count, seen := routes.deletes[change.Space]; seen {
				deletes[change.Space] = count + 1
			} else {
				// Check retention on the first delete after a restart.
				deletes[change.Space] = spacePurgeInterval
			}
		}
	}
	for space, count := range deletes {
		if count >= spacePurgeInterval {
			if err := pruneSpace(ctx, tx, space); err != nil {
				return nil, err
			}
			deletes[space] = 0
		}
	}
	epoch, err := readSpaceEpoch(ctx, tx)
	if err != nil {
		return nil, err
	}
	for i := range heads {
		head := &heads[i]
		if head.Revision == 0 {
			err := tx.QueryRowContext(ctx, `SELECT coalesce(max(revision), 0) FROM space_v2 WHERE space = ?`, head.Space).Scan(&head.Revision)
			if err != nil {
				return nil, err
			}
		}
		head.Cursor = spaceCursor(epoch, head.Revision)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for space, count := range deletes {
		routes.deletes[space] = count
	}
	routes.events.publishSpace(writes)
	return heads, nil
}

func writeSpaceChange(ctx context.Context, tx *sql.Tx, change spaceChange) (int64, error) {
	const next = `(SELECT coalesce(max(revision), 0) + 1 FROM space_v2 WHERE space = ?)`
	var reply *sql.Row
	if change.Value == nil {
		reply = tx.QueryRowContext(ctx, `UPDATE space_v2 SET value = NULL, revision = `+next+
			` WHERE space = ? AND key = ? AND value IS NOT NULL RETURNING revision`, change.Space, change.Space, change.Key)
	} else {
		reply = tx.QueryRowContext(ctx, `INSERT INTO space_v2 (space, key, value, revision) VALUES (?, ?, ?, `+next+`)
			ON CONFLICT (space, key) DO UPDATE SET value = excluded.value, revision = excluded.revision RETURNING revision`,
			change.Space, change.Key, *change.Value, change.Space)
	}
	var revision int64
	err := reply.Scan(&revision)
	return revision, err
}

func pruneSpace(ctx context.Context, tx *sql.Tx, space string) error {
	var floor int64
	err := tx.QueryRowContext(ctx, `SELECT revision FROM space_v2 WHERE space = ? AND value IS NULL
		ORDER BY revision DESC LIMIT 1 OFFSET ?`, space, spaceTombstoneLimit).Scan(&floor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM space_v2 WHERE space = ? AND value IS NULL AND revision <= ?`, space, floor); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO space_meta_v2 (space, floor) VALUES (?, ?)
		ON CONFLICT (space) DO UPDATE SET floor = excluded.floor`, space, floor)
	return err
}

func readSpaceEpoch(ctx context.Context, tx *sql.Tx) (string, error) {
	var epoch string
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM space_meta_v2 WHERE space = ''`).Scan(&epoch)
	return epoch, err
}

func (routes *spaceRoutes) pages(ctx context.Context, refs []spaceRef) ([]spacePage, error) {
	tx, err := routes.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	epoch, err := readSpaceEpoch(ctx, tx)
	if err != nil {
		return nil, err
	}
	pages := make([]spacePage, 0, len(refs))
	left := spacePageKeys
	for _, ref := range refs {
		page, read, err := readSpacePage(ctx, tx, epoch, ref, left)
		if err != nil {
			return nil, err
		}
		pages = append(pages, page)
		left -= read
		if left == 0 {
			break
		}
	}
	return pages, tx.Commit()
}

func readSpacePage(ctx context.Context, tx *sql.Tx, epoch string, ref spaceRef, limit int) (spacePage, int, error) {
	head, floor, err := spaceBounds(ctx, tx, ref.Space)
	if err != nil {
		return spacePage{}, 0, err
	}
	position, valid := parseSpaceCursor(epoch, ref.Cursor)
	since, until, delta := int64(0), head, false
	if valid {
		if position.head == nil && floor <= position.revision && position.revision <= head {
			since, delta = position.revision, true
		} else if position.head != nil && position.revision <= *position.head && *position.head <= head {
			since, until = position.revision, *position.head
		}
	}
	rows, err := selectSpaceRows(ctx, tx, ref.Space, since, until, delta, limit+1)
	if err != nil {
		return spacePage{}, 0, err
	}
	continued := len(rows) > limit
	if continued {
		rows = rows[:limit]
	}
	page := spacePage{spaceHead: spaceHead{Space: ref.Space}, Type: "snapshot", Epoch: epoch, Entries: make([]spaceEntry, 0, len(rows))}
	if delta {
		page.Type = "delta"
		deleted := make([]string, 0)
		page.Deleted = &deleted
	}
	for _, row := range rows {
		if row.value.Valid {
			page.Entries = append(page.Entries, spaceEntry{Key: row.key, Value: row.value.String})
		} else {
			*page.Deleted = append(*page.Deleted, row.key)
		}
	}
	page.Revision = until
	if delta || continued {
		page.Revision = since
		if len(rows) > 0 {
			page.Revision = rows[len(rows)-1].revision
		}
	}
	page.Cursor = spaceCursor(epoch, page.Revision)
	switch {
	case continued && delta:
		page.Next = page.Cursor
	case continued:
		page.Next = page.Cursor + "." + strconv.FormatInt(until, 10)
	case head > until:
		page.Next = page.Cursor
	}
	return page, len(rows), nil
}

func spaceBounds(ctx context.Context, tx *sql.Tx, space string) (head, floor int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT
		coalesce((SELECT max(revision) FROM space_v2 WHERE space = ?), 0),
		coalesce((SELECT floor FROM space_meta_v2 WHERE space = ?), 0)`, space, space).Scan(&head, &floor)
	return head, floor, err
}

func selectSpaceRows(ctx context.Context, tx *sql.Tx, space string, since, until int64, delta bool, limit int) ([]spaceRow, error) {
	query := `SELECT key, value, revision FROM space_v2 WHERE space = ? AND revision > ? AND revision <= ?`
	if !delta {
		query += ` AND value IS NOT NULL`
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY revision LIMIT ?`, space, since, until, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := make([]spaceRow, 0)
	for rows.Next() {
		var row spaceRow
		if err := rows.Scan(&row.key, &row.value, &row.revision); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
