package session

import (
	"context"
	"database/sql"
	"encoding/json"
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
	Native     *NativeFields
}

// NativeFields holds V2-only session values. Created and Archived override
// the base millisecond columns when fractional precision must be preserved.
type NativeFields struct {
	TitlePresent bool
	Variant      *string
	Metadata     json.RawMessage
	Permissions  json.RawMessage
	Fork         *V2Fork
	Revert       json.RawMessage
	Outcome      *string
	Created      *float64
	Busy         *float64
	Idle         *float64
	Viewed       *float64
	Archived     *float64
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
	session.time_created, time_updated, session.time_archived, agent, model_id, provider_id,
	native.title_present, native.model_variant, native.metadata, native.permissions,
	native.outcome, native.time_created, native.time_busy, native.time_idle, native.time_viewed, native.time_archived,
	lineage.fork, staged.revert
	FROM session LEFT JOIN session_v2_fields AS native ON native.session_id = session.id
	LEFT JOIN session_v2_fork AS lineage ON lineage.session_id = session.id
	LEFT JOIN session_v2_revert AS staged ON staged.session_id = session.id`

// GetV2 returns the persisted session by ID, or ErrNotFound.
func (s *Store) GetV2(ctx context.Context, id string) (ReadRow, error) {
	row, err := scanV2(s.db.QueryRowContext(ctx, selectV2Columns+" WHERE session.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return ReadRow{}, ErrNotFound
	}
	return row, err
}

// LatestRootV2Model returns the last model selected in an unarchived root session.
func (s *Store) LatestRootV2Model(ctx context.Context) (*V2ModelRef, error) {
	var model V2ModelRef
	err := s.db.QueryRowContext(ctx, `
		SELECT provider_id, model_id FROM session
		WHERE parent_id IS NULL AND time_archived IS NULL AND provider_id IS NOT NULL AND model_id IS NOT NULL
		ORDER BY time_updated DESC, id DESC LIMIT 1`).Scan(&model.ProviderID, &model.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &model, err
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
		conditions = append(conditions, "title GLOB ? AND COALESCE(native.title_present, 1)")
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
			conditions = append(conditions, "session.time_archived IS NOT NULL")
		} else {
			conditions = append(conditions, "session.time_archived IS NULL")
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
	var present sql.NullBool
	var metadata, permissions, fork, revert []byte
	var native NativeFields
	err := s.Scan(
		&row.ID, &row.ProjectID, &row.Slug, &row.Directory, &path, &parent,
		&row.Title, &row.Version, &row.Cost,
		&row.Tokens.Input, &row.Tokens.Output, &row.Tokens.Reasoning,
		&row.Tokens.Cache.Read, &row.Tokens.Cache.Write,
		&row.Time.Created, &row.Time.Updated, &row.Time.Archived, &agent, &model, &provider,
		&present, &native.Variant, &metadata, &permissions, &native.Outcome,
		&native.Created, &native.Busy, &native.Idle, &native.Viewed, &native.Archived, &fork, &revert,
	)
	if err != nil {
		return ReadRow{}, err
	}
	row.Path, row.ParentID, row.Agent = path.String, parent.String, agent.String
	row.ModelID, row.ProviderID = model.String, provider.String
	row.HasAgent, row.HasModel = agent.Valid, model.Valid && provider.Valid
	if present.Valid || fork != nil || revert != nil {
		native.TitlePresent = !present.Valid || present.Bool
		native.Metadata, native.Permissions, native.Revert = metadata, permissions, revert
		row.Native = &native
	}
	if fork != nil {
		if err := json.Unmarshal(fork, &native.Fork); err != nil {
			return ReadRow{}, err
		}
	}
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
