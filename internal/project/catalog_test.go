package project

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/storage"
)

func TestCatalogUpgradePreservesLegacyRowsAndPersistsDiscovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opcode42.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	for _, name := range []string{"0001_init.sql", "0002_push.sql"} {
		migration, err := os.ReadFile(filepath.Join("..", "storage", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		execSQL(t, legacy, string(migration))
	}
	execSQL(t, legacy, "PRAGMA user_version = 2")
	execSQL(t, legacy, `INSERT INTO project (id, worktree, name, time_created, time_updated)
		VALUES ('shared', '/legacy', 'Saved name', 11, 12), ('v1-only', '/other', NULL, 21, 22)`)
	execSQL(t, legacy, `INSERT INTO session (id, project_id, slug, directory, title, time_created, time_updated)
		VALUES ('ses_existing', 'shared', 'old', '/legacy', 'Saved title', 11, 12)`)
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	db := openCatalogDB(t, path)
	catalog := NewCatalog(db)
	empty := list(t, catalog, true)
	if string(marshal(t, empty)) != "[]" {
		t.Fatalf("catalog before discovery = %s", marshal(t, empty))
	}

	dir := t.TempDir()
	discover(t, catalog, Discovered{ID: "shared", Directory: dir, Canonical: dir})
	discover(t, catalog, Discovered{ID: "native", Directory: dir, Canonical: dir, VCS: "git"})
	want := list(t, catalog, false)
	if len(want) != 2 {
		t.Fatalf("catalog after discovery = %+v", want)
	}
	for _, item := range want {
		if item.ID == "shared" && (item.Name == nil || *item.Name != "Saved name" || item.VCS != nil) {
			t.Fatalf("unexpected catalog metadata = %+v", item)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db = openCatalogDB(t, path)
	if got := list(t, NewCatalog(db), false); !reflect.DeepEqual(got, want) {
		t.Fatalf("catalog after reopen = %s, want %s", marshal(t, got), marshal(t, want))
	}
	var id, worktree, name string
	var created, updated int64
	// The exact legacy schema is still readable after migration and discovery.
	if err := db.QueryRow(`SELECT * FROM project WHERE id = 'shared'`).Scan(&id, &worktree, &name, &created, &updated); err != nil {
		t.Fatal(err)
	}
	if id != "shared" || worktree != "/legacy" || name != "Saved name" || created != 11 || updated != 12 {
		t.Fatalf("legacy project changed: %q %q %q %d %d", id, worktree, name, created, updated)
	}
	var projectID, title string
	if err := db.QueryRow(`SELECT project_id, title FROM session WHERE id = 'ses_existing'`).Scan(&projectID, &title); err != nil {
		t.Fatal(err)
	}
	if projectID != "shared" || title != "Saved title" {
		t.Fatalf("legacy session changed: %q %q", projectID, title)
	}
	execSQL(t, db.DB, `INSERT OR IGNORE INTO project (id, worktree, time_created, time_updated)
		VALUES ('shared', '/legacy', 30, 30), ('v1-reopened', '/v1', 30, 30)`)
	if got := list(t, NewCatalog(db), true); !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy writer changed catalog: %s", marshal(t, got))
	}

	// Replay the DDL against populated tables as a competing opener that read
	// the previous schema version would do after the first opener commits.
	execSQL(t, db.DB, "PRAGMA user_version = 2")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	replayed := openCatalogDB(t, path)
	if got := list(t, NewCatalog(replayed), true); !reflect.DeepEqual(got, want) {
		t.Fatalf("migration replay changed the catalog: %s", marshal(t, got))
	}
}

func TestCatalogCloneDiscoveryAndActivity(t *testing.T) {
	db := openCatalogDB(t, filepath.Join(t.TempDir(), "opcode42.db"))
	catalog := NewCatalog(db)
	now := time.UnixMilli(10_000)
	catalog.now = func() time.Time { return now }
	main, clone, linked := t.TempDir(), t.TempDir(), t.TempDir()

	discover(t, catalog, Discovered{ID: "git", Directory: main, Canonical: main, VCS: "git"})
	initial := list(t, catalog, false)[0]
	if initial.Canonical != main || initial.Time.Created != 10_000 || initial.Time.Updated != 10_000 ||
		initial.Time.Active != 10_000 || string(marshal(t, initial.Sandboxes)) != "[]" {
		t.Fatalf("first discovery = %s", marshal(t, initial))
	}

	now = now.Add(time.Second)
	alternate := Discovered{ID: "git", Directory: clone, Canonical: clone, VCS: "git"}
	discover(t, catalog, alternate)
	discover(t, catalog, Discovered{ID: "git", Directory: linked, Canonical: main, VCS: "git"})
	discover(t, catalog, alternate)
	if got := list(t, catalog, false)[0]; !reflect.DeepEqual(got, initial) {
		t.Fatalf("repeated discovery mutated project: %s", marshal(t, got))
	}
	var checkoutCount int
	if err := db.QueryRow(`SELECT count(*) FROM project_checkout
		WHERE project_id = 'git' AND (
			(directory IN (?, ?) AND strategy IS NULL) OR (directory = ? AND strategy = 'git'))`,
		main, clone, linked).Scan(&checkoutCount); err != nil {
		t.Fatal(err)
	}
	if checkoutCount != 3 {
		t.Fatalf("recorded %d checkouts, want 3", checkoutCount)
	}

	// First touch after restarting the catalog advances only activity when the
	// primary checkout remains live.
	catalog = NewCatalog(db)
	now = now.Add(time.Second)
	catalog.now = func() time.Time { return now }
	discover(t, catalog, alternate)
	want := initial
	want.Time.Active = now.UnixMilli()
	if got := list(t, catalog, false)[0]; !reflect.DeepEqual(got, want) {
		t.Fatalf("first discovery after restart = %s, want %s", marshal(t, got), marshal(t, want))
	}

	if err := os.Remove(main); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db.DB, `UPDATE project_catalog SET time_archived = 12345 WHERE project_id = 'git'`)
	if got := list(t, catalog, false); len(got) != 0 {
		t.Fatalf("default list includes archived project: %s", marshal(t, got))
	}
	archived := list(t, catalog, true)[0]
	if archived.Time.Archived == nil || *archived.Time.Archived != 12345 {
		t.Fatalf("archived project time = %s", marshal(t, archived))
	}

	now = now.Add(time.Minute)
	discover(t, catalog, alternate)
	want.Canonical = clone
	want.Time.Updated = now.UnixMilli()
	want.Time.Active = now.UnixMilli()
	if got := list(t, catalog, false)[0]; !reflect.DeepEqual(got, want) {
		t.Fatalf("rediscovered project = %s, want %s", marshal(t, got), marshal(t, want))
	}

	execSQL(t, db.DB, `UPDATE project_catalog SET time_archived = 12346 WHERE project_id = 'git'`)
	discover(t, catalog, alternate)
	if got := list(t, catalog, false)[0]; !reflect.DeepEqual(got, want) {
		t.Fatalf("unarchiving changed project timestamps: %s", marshal(t, got))
	}

	plain := t.TempDir()
	discover(t, catalog, Discovered{ID: "aaa", Directory: plain, Canonical: plain})
	got := list(t, catalog, false)
	if len(got) != 2 || got[0].ID != "aaa" || got[1].ID != "git" {
		t.Fatalf("activity tie did not sort by ID: %s", marshal(t, got))
	}
	now = now.Add(time.Minute)
	discover(t, catalog, alternate)
	got = list(t, catalog, false)
	if got[0].ID != "git" || got[0].Time.Updated != want.Time.Updated {
		t.Fatalf("new activity did not move project first without updating metadata: %s", marshal(t, got))
	}
}

func TestCatalogDiscoveryRollsBackOnCheckoutFailure(t *testing.T) {
	db := openCatalogDB(t, filepath.Join(t.TempDir(), "opcode42.db"))
	catalog := NewCatalog(db)
	dir := t.TempDir()
	found := Discovered{ID: "git", Directory: dir, Canonical: dir, VCS: "git"}
	execSQL(t, db.DB, `CREATE TRIGGER fail_checkout BEFORE INSERT ON project_checkout
		BEGIN SELECT RAISE(ABORT, 'failed to record checkout'); END`)
	if _, err := catalog.Discover(t.Context(), found); err == nil {
		t.Fatal("discovery succeeded despite checkout failure")
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM project`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 || len(list(t, catalog, true)) != 0 {
		t.Fatal("failed discovery persisted an incomplete project")
	}
	execSQL(t, db.DB, `DROP TRIGGER fail_checkout`)
	discover(t, catalog, found)
	if got := list(t, catalog, false); len(got) != 1 || got[0].ID != found.ID {
		t.Fatalf("discovery retry failed: %s", marshal(t, got))
	}
}

func openCatalogDB(t *testing.T, path string) *storage.DB {
	t.Helper()
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func execSQL(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func discover(t *testing.T, catalog *Catalog, found Discovered) {
	t.Helper()
	if _, err := catalog.Discover(t.Context(), found); err != nil {
		t.Fatal(err)
	}
}

func list(t *testing.T, catalog *Catalog, includeArchived bool) []Info {
	t.Helper()
	items, err := catalog.List(t.Context(), includeArchived)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func marshal(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
