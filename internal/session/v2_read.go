package session

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// ReadRow adds persisted model and optional-field presence for the V2 view.
type ReadRow struct {
	Info
	ModelID    string
	ProviderID string
	HasAgent   bool
	HasModel   bool
}

// ReadFilter selects a page from the V2 session catalog. An empty ParentID
// includes all parents, and "null" selects roots. Subpath applies with Project.
type ReadFilter struct {
	Search    string
	ParentID  string
	Directory *string
	Project   *string
	Archived  *bool
	Subpath   *string
	Order     string
	Limit     int
	Anchor    *ReadAnchor
}

// ReadAnchor is the exclusive page boundary in the requested direction.
type ReadAnchor struct {
	ID string
	// Time is an epoch-millisecond bound and can be fractional.
	Time      float64
	Direction string
}

const selectV2Columns = `SELECT id, project_id, slug, directory, path, parent_id, title, version,
	cost, tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, tokens_cache_write,
	time_created, time_updated, time_archived, agent, model_id, provider_id FROM session`

// GetV2 returns the persisted session by ID, or ErrNotFound.
func (s *Store) GetV2(ctx context.Context, id string) (ReadRow, error) {
	row, err := scanV2(s.db.QueryRowContext(ctx, selectV2Columns+" WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return ReadRow{}, ErrNotFound
	}
	return row, err
}

// ListV2 reads a keyset page in the requested order.
func (s *Store) ListV2(ctx context.Context, filter ReadFilter) ([]ReadRow, error) {
	var conditions []string
	var args []any
	if filter.Directory != nil {
		conditions = append(conditions, "directory = ?")
		args = append(args, *filter.Directory)
	}
	if filter.Project != nil {
		conditions = append(conditions, "project_id = ?")
		args = append(args, *filter.Project)
		if filter.Subpath != nil {
			// Older Go daemons persisted the project root as SQL NULL.
			conditions = append(conditions, "COALESCE(path, '') = ?")
			args = append(args, *filter.Subpath)
		}
	}
	if filter.Search != "" {
		conditions = append(conditions, "title GLOB ?")
		args = append(args, v2TitlePattern(filter.Search))
	}
	switch filter.ParentID {
	case "null":
		conditions = append(conditions, "parent_id IS NULL")
	case "":
	default:
		conditions = append(conditions, "parent_id = ?")
		args = append(args, filter.ParentID)
	}
	if filter.Archived != nil {
		if *filter.Archived {
			conditions = append(conditions, "time_archived IS NOT NULL")
		} else {
			conditions = append(conditions, "time_archived IS NULL")
		}
	}

	previous := filter.Anchor != nil && filter.Anchor.Direction == "previous"
	ascending := filter.Order == "asc"
	if previous {
		ascending = !ascending
	}
	orderBy, boundary := " ORDER BY time_updated DESC, id DESC", "(time_updated, id) < (?, ?)"
	if ascending {
		orderBy, boundary = " ORDER BY time_updated ASC, id ASC", "(time_updated, id) > (?, ?)"
	}
	if filter.Anchor != nil {
		conditions = append(conditions, boundary)
		args = append(args, filter.Anchor.Time, filter.Anchor.ID)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	query := selectV2Columns
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, query+orderBy+" LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	page := []ReadRow{}
	for rows.Next() {
		row, err := scanV2(rows)
		if err != nil {
			return nil, err
		}
		page = append(page, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if previous {
		slices.Reverse(page)
	}
	return page, nil
}

func scanV2(s scanner) (ReadRow, error) {
	var row ReadRow
	var path, parent, agent, model, provider sql.NullString
	err := s.Scan(
		&row.ID, &row.ProjectID, &row.Slug, &row.Directory, &path, &parent,
		&row.Title, &row.Version, &row.Cost,
		&row.Tokens.Input, &row.Tokens.Output, &row.Tokens.Reasoning,
		&row.Tokens.Cache.Read, &row.Tokens.Cache.Write,
		&row.Time.Created, &row.Time.Updated, &row.Time.Archived, &agent, &model, &provider,
	)
	if err != nil {
		return ReadRow{}, err
	}
	row.Path, row.ParentID, row.Agent = path.String, parent.String, agent.String
	row.ModelID, row.ProviderID = model.String, provider.String
	row.HasAgent, row.HasModel = agent.Valid, model.Valid && provider.Valid
	return row, nil
}

// v2TitlePattern retains LIKE's % and _ wildcards and uses GLOB character
// classes for each letter's single-code-point lowercase and uppercase forms.
func v2TitlePattern(search string) string {
	lower := cases.Lower(language.Und)
	upper := cases.Upper(language.Und)
	var pattern strings.Builder
	pattern.WriteByte('*')
	for _, r := range search {
		switch r {
		case '%':
			pattern.WriteByte('*')
		case '_':
			pattern.WriteByte('?')
		case '*', '?', '[':
			pattern.WriteString("[" + string(r) + "]")
		default:
			char := string(r)
			forms := []string{char}
			for _, form := range []string{lower.String(char), upper.String(char)} {
				if utf8.RuneCountInString(form) == 1 && !slices.Contains(forms, form) {
					forms = append(forms, form)
				}
			}
			if len(forms) == 1 {
				pattern.WriteRune(r)
			} else {
				pattern.WriteString("[" + strings.Join(forms, "") + "]")
			}
		}
	}
	pattern.WriteByte('*')
	return pattern.String()
}
