package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

func TestCreateV2ConcurrentRetry(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concurrent.db")
	first := openV2WriteTestStore(t, path)
	seedV2WriteTestProjects(t, first)
	second := openV2WriteTestStore(t, path)

	type result struct {
		row ReadRow
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 12)
	for i := range cap(results) {
		go func() {
			<-start
			store := first
			row := v2WriteTestRow("ses_race")
			if i%2 != 0 {
				store = second
				row.ProjectID, row.Directory = "two", "/two"
			}
			row.Title = fmt.Sprintf("request %d", i)
			row.Native.TitlePresent = true
			saved, err := store.CreateV2(ctx, row)
			results <- result{saved, err}
		}()
	}
	close(start)
	winner := <-results
	if winner.err != nil {
		t.Fatal(winner.err)
	}
	for range cap(results) - 1 {
		got := <-results
		if got.err != nil || !reflect.DeepEqual(got.row, winner.row) {
			t.Fatalf("concurrent create = %+v, %v; want %+v", got.row, got.err, winner.row)
		}
	}
	retry := v2WriteTestRow("ses_race")
	retry.ParentID, retry.ProjectID = "ses_missing", "missing"
	got, err := second.CreateV2(ctx, retry)
	if err != nil || !reflect.DeepEqual(got, winner.row) {
		t.Fatalf("changed retry = %+v, %v; want original %+v", got, err, winner.row)
	}
}

func TestV2WriteRaceRecordsOnlyWinningProject(t *testing.T) {
	for _, tc := range []struct {
		name      string
		importing bool
		uniqueID  bool
	}{
		{name: "create"},
		{name: "import with conflicting session", importing: true},
		{name: "import with conflicting message", importing: true, uniqueID: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "projects.db")
			stores := []*Store{openV2WriteTestStore(t, path), openV2WriteTestStore(t, path)}
			type result struct {
				row       ReadRow
				requestID string
				err       error
			}
			start := make(chan struct{})
			results := make(chan result, len(stores))
			for i, store := range stores {
				dir := t.TempDir()
				found := project.Discovered{ID: fmt.Sprintf("project_%d", i), Directory: dir, Canonical: dir, VCS: "git"}
				catalog := project.NewCatalog(store.db)
				row := v2WriteTestRow("ses_shared")
				row.Directory = dir
				if tc.uniqueID {
					row.ID = fmt.Sprintf("ses_%d", i)
				}
				go func() {
					<-start
					var saved ReadRow
					var err error
					if tc.importing {
						records := []json.RawMessage{json.RawMessage(`{"id":"msg_shared","type":"user"}`)}
						saved, err = store.ImportV2At(ctx, row, records, catalog, found)
					} else {
						saved, _, err = store.CreateV2At(ctx, row, catalog, found)
					}
					results <- result{saved, row.ID, err}
				}()
			}
			close(start)
			winner, other := <-results, <-results
			if winner.err != nil {
				winner, other = other, winner
			}
			if winner.err != nil {
				t.Fatal(winner.err)
			}
			switch {
			case tc.uniqueID:
				assertV2Conflict(t, other.err, other.requestID, "Session messages already exist: ")
			case tc.importing:
				assertV2Conflict(t, other.err, other.requestID, "Session already exists: ")
			default:
				if other.err != nil || !reflect.DeepEqual(other.row, winner.row) {
					t.Fatalf("create retry = %+v, %v; want %+v", other.row, other.err, winner.row)
				}
			}

			projects, err := project.NewCatalog(stores[0].db).List(ctx, true)
			if err != nil || len(projects) != 1 || projects[0].ID != winner.row.ProjectID {
				t.Fatalf("projects after race = %+v, %v; want only %q", projects, err, winner.row.ProjectID)
			}
			assertV2ProjectCounts(t, stores[0], 1)
		})
	}
}

func TestV2WriteRollsBackDiscoveredProject(t *testing.T) {
	store := newTestStore(t)
	dir := t.TempDir()
	found := project.Discovered{ID: "project_new", Directory: dir, Canonical: dir, VCS: "git"}
	row := v2WriteTestRow("ses_invalid")
	row.Directory = dir
	records := []json.RawMessage{json.RawMessage(`{"id":"msg_invalid","type":"invalid"}`)}
	if _, err := store.ImportV2At(t.Context(), row, records, project.NewCatalog(store.db), found); err == nil {
		t.Fatal("invalid transcript unexpectedly imported")
	}
	assertV2ProjectCounts(t, store, 0)
}

func assertV2ProjectCounts(t *testing.T, store *Store, expected int) {
	t.Helper()
	for _, table := range []string{"project", "project_catalog", "project_checkout"} {
		var count int
		if err := store.db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != expected {
			t.Fatalf("count in %s = %d, %v; want %d", table, count, err, expected)
		}
	}
}

func TestV2WriteChecksParent(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	seedV2WriteTestProjects(t, store)
	row := v2WriteTestRow("ses_child")
	for _, parent := range []string{"ses_missing", row.ID} {
		row.ParentID = parent
		_, err := store.CreateV2(ctx, row)
		if got, ok := errors.AsType[*NativeParentNotFoundError](err); !ok || got.ID != parent {
			t.Fatalf("CreateV2 parent %q error = %v", parent, err)
		}
	}
	parent, err := store.CreateV2(ctx, v2WriteTestRow("ses_parent"))
	if err != nil {
		t.Fatal(err)
	}
	row.ParentID, row.ProjectID, row.Directory = parent.ID, "two", "/two"
	got, err := store.ImportV2(ctx, row, nil)
	if err != nil || got.ParentID != parent.ID || got.ProjectID != "two" {
		t.Fatalf("ImportV2 cross-project child = %+v, %v", got, err)
	}
}

func TestCheckImportConflictPrecedence(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	seedV2WriteTestProjects(t, store)
	parent := v2WriteTestRow("ses_owner")
	persisted := json.RawMessage(`{"id":"msg_persisted","type":"user"}`)
	if _, err := store.ImportV2(ctx, parent, []json.RawMessage{persisted}); err != nil {
		t.Fatal(err)
	}

	const missingParent = "ses_missing_parent"
	assertV2Conflict(t, store.CheckImport(ctx, parent.ID, missingParent, []json.RawMessage{persisted}),
		parent.ID, "Session already exists: ")

	const child = "ses_child"
	assertV2Conflict(t, store.CheckImport(ctx, child, missingParent, []json.RawMessage{persisted}),
		child, "Session messages already exist: ")
	novel := json.RawMessage(`{"id":"msg_new","type":"user"}`)
	assertV2Conflict(t, store.CheckImport(ctx, child, missingParent, []json.RawMessage{novel, novel}),
		child, "Session messages already exist: ")
	err := store.CheckImport(ctx, child, missingParent, []json.RawMessage{novel})
	if got, ok := errors.AsType[*NativeParentNotFoundError](err); !ok || got.ID != missingParent {
		t.Fatalf("CheckImport parent error = %v", err)
	}
	if err := store.CheckImport(ctx, child, parent.ID, []json.RawMessage{novel}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetV2(ctx, child); !errors.Is(err, ErrNotFound) {
		t.Fatalf("preflight changed session state: %v", err)
	}
	row := v2WriteTestRow(child)
	row.ParentID = parent.ID
	if _, err := store.ImportV2(ctx, row, []json.RawMessage{novel}); err != nil {
		t.Fatalf("preflight reserved message IDs: %v", err)
	}
}

func TestCheckImportLargeBatch(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	seedV2WriteTestProjects(t, store)
	// Exceed SQLite's usual host-parameter budget with unique message IDs.
	records := make([]json.RawMessage, 33000)
	for i := range records {
		records[i] = json.RawMessage(fmt.Sprintf(`{"id":"msg_preflight_%d","type":"user"}`, i))
	}
	if err := store.CheckImport(ctx, "ses_large", "", records); err != nil {
		t.Fatalf("large preflight: %v", err)
	}
	if _, err := store.ImportV2(ctx, v2WriteTestRow("ses_existing"), records[len(records)-1:]); err != nil {
		t.Fatal(err)
	}
	assertV2Conflict(t, store.CheckImport(ctx, "ses_large", "", records), "ses_large", "Session messages already exist: ")
}

func TestImportV2FailuresAreAtomic(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	seedV2WriteTestProjects(t, store)
	owner := v2WriteTestRow("ses_owner")
	taken := json.RawMessage(`{"id":"msg_taken","type":"user","text":"existing"}`)
	if _, err := store.ImportV2(ctx, owner, []json.RawMessage{taken}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO message (id,session_id,role,data,time_created,time_updated)
		VALUES ('msg_legacy','ses_owner','user','{"id":"msg_legacy","sessionID":"ses_owner","role":"user"}',0,0)`); err != nil {
		t.Fatal(err)
	}
	create := v2WriteTestRow("ses_created")
	if _, err := store.CreateV2(ctx, create); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{owner.ID, create.ID} {
		row := v2WriteTestRow(id)
		row.ParentID = "ses_missing"
		_, err := store.ImportV2(ctx, row, nil)
		assertV2Conflict(t, err, id, "Session already exists: ")
	}
	if _, err := store.ImportV2(ctx, owner, []json.RawMessage{taken}); err == nil {
		t.Fatal("byte-identical import retry succeeded")
	} else {
		assertV2Conflict(t, err, owner.ID, "Session already exists: ")
	}

	for _, tc := range []struct {
		name      string
		offending json.RawMessage
		conflict  bool
	}{
		{"cross-session", taken, true},
		{"same-batch", json.RawMessage(`{"id":"msg_same-batch","type":"user"}`), true},
		{"legacy-message", json.RawMessage(`{"id":"msg_legacy","type":"user"}`), true},
		{"constraint", json.RawMessage(`{"id":"msg_invalid","type":"invalid"}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := v2WriteTestRow("ses_" + tc.name)
			row.ProjectID, row.Directory = "two", "/two"
			available := json.RawMessage(fmt.Sprintf(`{"id":"msg_%s","type":"user"}`, tc.name))
			_, err := store.ImportV2(ctx, row, []json.RawMessage{available, tc.offending})
			if tc.conflict {
				assertV2Conflict(t, err, row.ID, "Session messages already exist: ")
			} else if _, ok := errors.AsType[*NativeConflictError](err); err == nil || ok {
				t.Fatalf("constraint error = %v, want a non-conflict error", err)
			}
			if _, err := store.GetV2(ctx, row.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("failed import persisted session: %v", err)
			}
			// The same session and the first record are reusable after rollback.
			if _, err := store.ImportV2(ctx, row, []json.RawMessage{available}); err != nil {
				t.Fatalf("corrected import failed: %v", err)
			}
		})
	}
}

func TestV2WriteMigrationReplayAndLegacyReads(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "reopen.db")
	store := openV2WriteTestStore(t, path)
	seedV2WriteTestProjects(t, store)
	legacy, err := store.Create(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Recreate a database at the prior migration with a real V1 row.
	if _, err := store.db.Exec(`DROP TRIGGER session_v2_fields_from_title;
		DROP TRIGGER session_v2_fields_from_archive;
		DROP TABLE session_v2_fields;
		PRAGMA user_version = 4`); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store = openV2WriteTestStore(t, path)
	if got, err := store.GetV2(ctx, legacy.ID); err != nil || got.Native != nil || !reflect.DeepEqual(got.Info, legacy) {
		t.Fatalf("migrated legacy row = %+v, %v; want %+v", got, err, legacy)
	}
	if got, err := store.CreateV2(ctx, v2WriteTestRow(legacy.ID)); err != nil || got.Native != nil || !reflect.DeepEqual(got.Info, legacy) {
		t.Fatalf("create retry on legacy row = %+v, %v; want %+v", got, err, legacy)
	}

	absent, err := store.CreateV2(ctx, v2WriteTestRow("ses_untitled"))
	if err != nil || absent.Native == nil || absent.Native.TitlePresent {
		t.Fatalf("untitled session = %+v, %v", absent, err)
	}
	rich := v2WriteTestRow("ses_imported")
	rich.HasAgent, rich.HasModel = true, true
	rich.ModelID, rich.ProviderID = "model", "provider"
	rich.Cost = 1.25
	rich.Tokens = Tokens{Input: 0.375, Output: 3, Reasoning: 4, Cache: Cache{Read: 5, Write: 6.125}}
	rich.Native = &NativeFields{
		TitlePresent: true,
		Variant:      new(""),
		Metadata:     json.RawMessage(`{"nested": {"n": 1}}`),
		Permissions:  json.RawMessage(`[]`),
		Outcome:      new("succeeded"),
		Created:      new(1.75),
		Busy:         new(2.5),
		Idle:         new(3.5),
		Viewed:       new(4.5),
		Archived:     new(-0.25),
	}
	records := []json.RawMessage{
		json.RawMessage(`{ "id":"msg_z", "type":"user", "time":{"created":2} }`),
		json.RawMessage(`{"id":"msg_a","type":"user","time":{"created":1}}`),
	}
	saved, err := store.ImportV2(ctx, rich, records)
	if err != nil || !reflect.DeepEqual(saved.Native, rich.Native) || !saved.HasAgent || !saved.HasModel ||
		saved.Agent != "" || saved.ModelID != rich.ModelID || saved.ProviderID != rich.ProviderID ||
		saved.Cost != rich.Cost || saved.Tokens != rich.Tokens {
		t.Fatalf("import row = %+v, fields %+v, error %v", saved, saved.Native, err)
	}
	assertV2IDs(t, store, ReadFilter{Project: new("one"), Search: "%"}, []string{rich.ID})
	assertV2IDs(t, store, ReadFilter{Project: new("one"), Archived: new(true)}, []string{rich.ID})
	assertV2IDs(t, store, ReadFilter{Project: new("one"), Archived: new(false)}, []string{absent.ID})
	if legacyView, err := store.Get(ctx, rich.ID); err != nil || legacyView.Time.Created != 1 ||
		legacyView.Time.Archived == nil || *legacyView.Time.Archived != 0 || legacyView.Tokens != rich.Tokens {
		t.Fatalf("V1 read of imported timestamps = %+v, error %v", legacyView, err)
	}

	if _, err := store.db.Exec("PRAGMA user_version = 4"); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store = openV2WriteTestStore(t, path)
	if got, err := store.GetV2(ctx, rich.ID); err != nil || !reflect.DeepEqual(got, saved) {
		t.Fatalf("reopened row = %+v, %v; want %+v", got, err, saved)
	}
	transcripts := transcript.NewStore(store.db)
	entries, err := transcripts.List(ctx, rich.ID, transcript.Filter{Order: "asc"})
	if err != nil || len(entries) != len(records) {
		t.Fatalf("reopened transcript = %+v, %v", entries, err)
	}
	for i, entry := range entries {
		if !reflect.DeepEqual(entry.Native, records[i]) {
			t.Fatalf("reopened transcript entry %d = %s; want %s", i, entry.Native, records[i])
		}
	}

	if _, err := store.Update(ctx, rich.ID, UpdateParams{Archived: new(int64(0))}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(ctx, absent.ID, UpdateParams{Title: new("")}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetV2(ctx, rich.ID)
	if err != nil || got.Native == nil || got.Native.Archived != nil || got.Time.Archived == nil || *got.Time.Archived != 0 {
		t.Fatalf("legacy archive update = %+v, %v", got, err)
	}
	got, err = store.GetV2(ctx, absent.ID)
	if err != nil || got.Native == nil || !got.Native.TitlePresent {
		t.Fatalf("legacy title update = %+v, %v", got, err)
	}
}

func assertV2Conflict(t *testing.T, err error, resource, prefix string) {
	t.Helper()
	got, ok := errors.AsType[*NativeConflictError](err)
	if !ok || got.Resource != resource || got.Message != prefix+resource {
		t.Fatalf("conflict = %+v, %v; want %q, %q", got, err, resource, prefix+resource)
	}
}

func openV2WriteTestStore(t *testing.T, path string) *Store {
	t.Helper()
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewStore(db)
}

func seedV2WriteTestProjects(t *testing.T, store *Store) {
	t.Helper()
	if _, err := store.db.Exec(`INSERT INTO project (id,worktree,time_created,time_updated)
		VALUES ('one','/one',0,0), ('two','/two',0,0)`); err != nil {
		t.Fatal(err)
	}
}

func v2WriteTestRow(id string) ReadRow {
	return ReadRow{
		Info:   Info{ID: id, ProjectID: "one", Directory: "/one", Time: Time{Created: 1, Updated: 2}},
		Native: &NativeFields{},
	}
}
