package session

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestV2SessionReadFilters(t *testing.T) {
	store := newV2ReadTestStore(t)
	archived, unarchived := true, false
	root, sub := "", "sub"
	tests := []struct {
		name   string
		filter ReadFilter
		want   []string
	}{
		{"global", ReadFilter{}, []string{"ses_e", "ses_d", "ses_c", "ses_b", "ses_a"}},
		{"roots", ReadFilter{ParentID: "null"}, []string{"ses_e", "ses_d", "ses_c", "ses_a"}},
		{"parent", ReadFilter{ParentID: "ses_a"}, []string{"ses_b"}},
		{"archived includes timestamp zero", ReadFilter{Archived: &archived}, []string{"ses_b"}},
		{"unarchived", ReadFilter{Archived: &unarchived}, []string{"ses_e", "ses_d", "ses_c", "ses_a"}},
		{"directory", ReadFilter{Directory: new("/one/sub")}, []string{"ses_b"}},
		{"directory literal", ReadFilter{Directory: new("/one/sub/.")}, nil},
		{"explicit empty directory", ReadFilter{Directory: new("")}, nil},
		{"project", ReadFilter{Project: new("one")}, []string{"ses_e", "ses_d", "ses_b", "ses_a"}},
		{"explicit empty project", ReadFilter{Project: new("")}, nil},
		{"project and directory combined", ReadFilter{Project: new("two"), Directory: new("/one/sub")}, nil},
		{"project root is empty stored path", ReadFilter{Project: new("one"), Subpath: &root}, []string{"ses_a"}},
		{"project root is null stored path", ReadFilter{Project: new("two"), Subpath: &root}, []string{"ses_c"}},
		{"project subpath", ReadFilter{Project: new("one"), Subpath: &sub}, []string{"ses_b"}},
		{"unscoped subpath", ReadFilter{Subpath: &sub}, []string{"ses_e", "ses_d", "ses_c", "ses_b", "ses_a"}},
		{"wildcards and Unicode title", ReadFilter{Search: "т_%bEtA"}, []string{"ses_c", "ses_b", "ses_a"}},
		{"literal GLOB metacharacters", ReadFilter{Search: "[*?]"}, []string{"ses_a"}},
		{"ignore uppercase expansion", ReadFilter{Search: "ß"}, []string{"ses_e"}},
		{"ignore lowercase expansion", ReadFilter{Search: "İ"}, []string{"ses_d"}},
		{"search title only", ReadFilter{Search: "one/sub"}, nil},
		{"search with scope", ReadFilter{Search: "beta", Project: new("one"), Archived: &archived}, []string{"ses_b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertV2IDs(t, store, tt.filter, tt.want)
		})
	}
}

func TestV2SessionReadPagination(t *testing.T) {
	store := newV2ReadTestStore(t)

	assertV2IDs(t, store, ReadFilter{Limit: 2}, []string{"ses_e", "ses_d"})
	assertV2IDs(t, store, ReadFilter{Limit: 2, Anchor: &ReadAnchor{ID: "ses_d", Time: 30, Direction: "next"}},
		[]string{"ses_c", "ses_b"})
	assertV2IDs(t, store, ReadFilter{Limit: 2, Anchor: &ReadAnchor{ID: "ses_c", Time: 20, Direction: "previous"}},
		[]string{"ses_e", "ses_d"})
	assertV2IDs(t, store, ReadFilter{Limit: 2, Anchor: &ReadAnchor{ID: "ses_b", Time: 20, Direction: "next"}},
		[]string{"ses_a"})
	assertV2IDs(t, store, ReadFilter{Limit: 2, Anchor: &ReadAnchor{ID: "ses_a", Time: 10, Direction: "next"}}, nil)
	assertV2IDs(t, store, ReadFilter{Limit: 2, Anchor: &ReadAnchor{ID: "ses_e", Time: 40, Direction: "previous"}}, nil)

	assertV2IDs(t, store, ReadFilter{Order: "asc", Limit: 2}, []string{"ses_a", "ses_b"})
	assertV2IDs(t, store, ReadFilter{Order: "asc", Limit: 2, Anchor: &ReadAnchor{ID: "ses_b", Time: 20, Direction: "next"}},
		[]string{"ses_c", "ses_d"})
	assertV2IDs(t, store, ReadFilter{Order: "asc", Limit: 2, Anchor: &ReadAnchor{ID: "ses_c", Time: 20, Direction: "previous"}},
		[]string{"ses_a", "ses_b"})
	// Tuple anchors remain usable after deletion or when a bound falls between rows.
	assertV2IDs(t, store, ReadFilter{Order: "asc", Limit: 2, Anchor: &ReadAnchor{ID: "ses_bb", Time: 20, Direction: "next"}},
		[]string{"ses_c", "ses_d"})
	assertV2IDs(t, store, ReadFilter{Limit: 2, Anchor: &ReadAnchor{ID: "ses_a", Time: 20.5, Direction: "next"}},
		[]string{"ses_c", "ses_b"})
}

func TestV2SessionReadLimit(t *testing.T) {
	store := newV2ReadTestStore(t)
	ctx := context.Background()
	_, err := store.db.ExecContext(ctx, `WITH RECURSIVE seeds(n) AS (
		SELECT 1 UNION ALL SELECT n + 1 FROM seeds WHERE n < 205
	) INSERT INTO session (id, project_id, slug, directory, time_created, time_updated)
		SELECT printf('ses_bulk%03d', n), 'one', '', '/one', n, n FROM seeds`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ limit, count int }{{0, 50}, {203, 203}} {
		rows, err := store.ListV2(ctx, ReadFilter{Limit: tc.limit})
		if err != nil || len(rows) != tc.count {
			t.Fatalf("ListV2(limit=%d) gave %d rows and %v, want %d rows", tc.limit, len(rows), err, tc.count)
		}
	}
}

func TestV2SessionReadDetail(t *testing.T) {
	store := newV2ReadTestStore(t)
	ctx := context.Background()
	row, err := store.GetV2(ctx, "ses_b")
	if err != nil {
		t.Fatal(err)
	}
	if row.ID != "ses_b" || row.Title != "тO beta" || row.ProjectID != "one" || row.Directory != "/one/sub" ||
		row.Path != "sub" || row.ParentID != "ses_a" || row.Agent != "build" || row.ModelID != "model" || row.ProviderID != "provider" ||
		row.Time.Created != 5 || row.Time.Updated != 20 || row.Time.Archived == nil || *row.Time.Archived != 0 ||
		row.Cost != 1.25 || row.Tokens != (Tokens{Input: 3, Output: 4, Reasoning: 5, Cache: Cache{Read: 6, Write: 7}}) {
		t.Fatalf("GetV2 populated row = %+v", row)
	}
	row, err = store.GetV2(ctx, "ses_c")
	if err != nil || row.Path != "" || row.ParentID != "" || row.Agent != "" || row.ModelID != "" ||
		row.ProviderID != "" || row.Time.Archived != nil {
		t.Fatalf("GetV2 nullable row = %+v, %v", row, err)
	}
	if _, err := store.GetV2(ctx, "ses_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetV2 missing row error = %v, want %v", err, ErrNotFound)
	}
}

func newV2ReadTestStore(t *testing.T) *Store {
	t.Helper()
	store := newTestStore(t)
	_, err := store.db.ExecContext(context.Background(), `
		INSERT INTO project (id, worktree, time_created, time_updated) VALUES
			('one', '/one', 1, 1), ('two', '/two', 1, 1);
		INSERT INTO session (id, project_id, slug, directory, path, parent_id, title, time_created, time_updated) VALUES
			('ses_a', 'one', '', '/one', '', NULL, 'ТО beta [*?]', 1, 10),
			('ses_b', 'one', '', '/one/sub', 'sub', 'ses_a', 'тO beta', 5, 20),
			('ses_c', 'two', '', '/two', NULL, NULL, 'ТОZ BeTa', 3, 20),
			('ses_d', 'one', '', '/one/other', 'other', NULL, 'İ SS', 2, 30),
			('ses_e', 'one', '', '/one/other', 'other', NULL, 'i ß', 4, 40);
		UPDATE session SET time_archived = 0, agent = 'build', model_id = 'model', provider_id = 'provider',
			cost = 1.25, tokens_input = 3, tokens_output = 4, tokens_reasoning = 5, tokens_cache_read = 6, tokens_cache_write = 7
		WHERE id = 'ses_b';`)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func assertV2IDs(t *testing.T, store *Store, filter ReadFilter, want []string) {
	t.Helper()
	rows, err := store.ListV2(context.Background(), filter)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ListV2 returned %v, want %v", ids, want)
	}
}
