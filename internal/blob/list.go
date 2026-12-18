package blob

import (
	"context"
	"slices"
	"strings"
)

// Filter scopes a list page and holds the position from its cursor.
type Filter struct {
	SessionID *string
	MIME      *string
	Limit     int
	After     *Anchor
}

// Anchor is the exclusive edge of a previous or next page.
type Anchor struct {
	ID       string
	Time     float64
	Previous bool
}

// List returns the newest matching blobs first, even when reading a previous page.
func (s *Store) List(ctx context.Context, filter Filter) ([]Info, error) {
	conditions := make([]string, 0, 3)
	args := make([]any, 0, 7)
	if filter.SessionID != nil {
		conditions = append(conditions, "session_id = ?")
		args = append(args, *filter.SessionID)
	}
	if filter.MIME != nil {
		conditions = append(conditions, "substr(mime, 1, length(?)) = ?")
		args = append(args, *filter.MIME, *filter.MIME)
	}
	order, boundary := "time_created DESC, id ASC", "time_created < ? OR (time_created = ? AND id > ?)"
	if filter.After != nil {
		if filter.After.Previous {
			order, boundary = "time_created ASC, id DESC", "time_created > ? OR (time_created = ? AND id < ?)"
		}
		conditions = append(conditions, "("+boundary+")")
		args = append(args, filter.After.Time, filter.After.Time, filter.After.ID)
	}
	query := "SELECT " + columns + " FROM blob_v2"
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	rows, err := s.database.QueryContext(ctx, query+" ORDER BY "+order+" LIMIT ?", append(args, filter.Limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	page := []Info{}
	for rows.Next() {
		info, err := readInfo(rows)
		if err != nil {
			return nil, err
		}
		page = append(page, info)
	}
	if filter.After != nil && filter.After.Previous {
		slices.Reverse(page)
	}
	return page, rows.Err()
}
