package project

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCatalogWorktreesOrderAndProjectLookup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opcode42.db")
	db := openCatalogDB(t, path)
	catalog := NewCatalog(db)
	main, linkedOne, linkedTwo := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{main, linkedOne, linkedTwo, linkedOne} {
		discover(t, catalog, Discovered{ID: "git", Directory: dir, Canonical: main, VCS: "git"})
	}
	plain := t.TempDir()
	discover(t, catalog, Discovered{ID: "plain", Directory: plain, Canonical: plain})

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	catalog = NewCatalog(openCatalogDB(t, path))
	ctx := t.Context()
	info, err := catalog.Get(ctx, "git")
	if err != nil || info.ID != "git" || info.Canonical != main || info.VCS == nil || *info.VCS != "git" {
		t.Fatalf("Get git = %+v, %v", info, err)
	}
	got, err := catalog.Worktrees(ctx, info.ID)
	want := []Checkout{{Directory: linkedTwo, Strategy: "git"}, {Directory: linkedOne, Strategy: "git"}, {Directory: main}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("git worktrees = %+v, %v, want %+v", got, err, want)
	}
	got, err = catalog.Worktrees(ctx, "plain")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("plain worktrees = %+v, %v, want empty array", got, err)
	}
	_, getErr := catalog.Get(ctx, "missing")
	_, listErr := catalog.Worktrees(ctx, "missing")
	for _, err := range []error{getErr, listErr} {
		if missing, ok := errors.AsType[*NotFoundError](err); !ok || missing.ProjectID != "missing" {
			t.Fatalf("missing project returned %v", err)
		}
	}
}
