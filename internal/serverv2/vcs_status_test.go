package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestVCSStatusChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	state := t.TempDir()
	ctx := context.Background()
	write := func(directory, name, content string) {
		t.Helper()
		path := filepath.Join(directory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(directory string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{
			"-c", "user.name=VCS Status Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false",
		}, args...)...)
		cmd.Dir = directory
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	assertStatus := func(directory string, want []vcsFileStatus) {
		t.Helper()
		routes := vcsRoutes{cwd: state}
		response := httptest.NewRecorder()
		routes.status(response, httptest.NewRequest(http.MethodGet, "/api/vcs/status?"+queryLocationDirectory(directory), nil))
		var got vcsResponse[[]vcsFileStatus]
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || got.Location.Directory != directory || !reflect.DeepEqual(got.Data, want) {
			t.Fatalf("status in %q: got %s, want changes %+v", directory, response.Body, want)
		}
	}
	row := func(path, kind string, additions, deletions int) vcsFileStatus {
		return vcsFileStatus{File: path, Status: kind, vcsGitStat: vcsGitStat{Additions: additions, Deletions: deletions}}
	}
	main := filepath.Join(state, "main")
	git(state, "init", "--quiet", "-b", "main", main)
	write(main, ".gitignore", "*.tmp\n")
	write(main, "nested/inside.txt", "before\n")
	write(main, "binary.dat", "before\x00binary")
	write(main, "delete.txt", "remove me\nstill gone\n")
	write(main, "old name.txt", "renamed content\n")
	write(main, "staged.txt", "before\n")
	git(main, "add", "--all")
	git(main, "commit", "--quiet", "-m", "base")
	checkout := filepath.Join(state, "linked λ")
	git(main, "worktree", "add", "--quiet", "-b", "review", checkout)
	write(checkout, "binary.dat", "after\x00binary")
	git(checkout, "rm", "--quiet", "delete.txt")
	git(checkout, "mv", "old name.txt", "new name.txt")
	write(checkout, "staged.txt", "staged\n")
	git(checkout, "add", "staged.txt")
	write(checkout, "staged.txt", "staged\nunstaged\n")
	write(checkout, "nested/inside.txt", "after\n")
	write(checkout, "nested/new inside.txt", "one\ntwo\n")
	write(checkout, "weird\tname.txt", "untracked\n")
	write(checkout, "nested/ignored.tmp", "hidden\n")
	assertStatus(checkout, []vcsFileStatus{
		row("binary.dat", "modified", 0, 0), row("delete.txt", "deleted", 0, 2),
		row("nested/inside.txt", "modified", 1, 1), row("nested/new inside.txt", "added", 2, 0),
		row("new name.txt", "added", 1, 0), row("old name.txt", "deleted", 0, 1),
		row("staged.txt", "modified", 2, 1), row("weird\tname.txt", "added", 1, 0),
	})
	assertStatus(filepath.Join(checkout, "nested"), []vcsFileStatus{
		row("nested/inside.txt", "modified", 1, 1), row("nested/new inside.txt", "added", 2, 0),
	})
	assertStatus(state, []vcsFileStatus{})

	unborn := filepath.Join(state, "unborn")
	git(state, "init", "--quiet", "--object-format=sha1", "-b", "main", unborn)
	write(unborn, "pending.txt", "indexed\n")
	git(unborn, "add", "pending.txt")
	write(unborn, "pending.txt", "indexed\nextra\n")
	write(unborn, "untracked.txt", "untracked\n")
	assertStatus(unborn, []vcsFileStatus{row("pending.txt", "added", 2, 0), row("untracked.txt", "added", 1, 0)})
	emptyBlob := filepath.Join(unborn, ".git", "objects", "e6", "9de29bb2d1d6434b8b29ae775ad8c2e48c5391")
	if _, err := os.Stat(emptyBlob); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untracked stats wrote to the real Git object store: %v", err)
	}

	// A folded directory must list its immediate children when selected. The
	// fixture exceeds the row budget and begins with an ignored filename.
	for index := range 501 {
		write(checkout, fmt.Sprintf("fresh/item-%03d/child.txt", index), "file\n")
	}
	write(checkout, "fresh/0ignored.tmp", "ignored\n")
	root := vcsGitWorktree(ctx, checkout)
	items, more := vcsGitStatusItems(ctx, checkout, root, "folders")
	if more || !slices.ContainsFunc(items, func(item vcsGitItem) bool { return item.File == "fresh/" }) {
		t.Fatalf("root folder selection: items=%+v more=%t", items, more)
	}
	fresh := filepath.Join(checkout, "fresh")
	if prefix := vcsGitScopePrefix(fresh, root); prefix != "fresh" {
		t.Fatalf("folder sentinel scope = %q", prefix)
	}
	items, more = vcsGitStatusItems(ctx, fresh, root, "folders")
	if !more || len(items) != 500 || items[0] != (vcsGitItem{File: "fresh/item-000/", Code: "??", Status: "added"}) ||
		items[499].File != "fresh/item-499/" {
		t.Fatalf("selected folder did not return first 500 immediate folders, got %d items and more=%t", len(items), more)
	}
	items, more = vcsGitStatusItems(ctx, filepath.Join(fresh, "item-000"), root, "folders")
	if more || len(items) != 1 || items[0].File != "fresh/item-000/child.txt" {
		t.Fatalf("selected child folder: items=%+v more=%t", items, more)
	}
}
