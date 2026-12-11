package serverv2

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rotemmiz/opcode42/internal/worktree"
)

func TestSessionSnapshotKeepsWorktreeIndexSeparate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	ctx := context.Background()
	root := worktree.Resolve(t.TempDir())
	run := func(args ...string) string {
		t.Helper()
		output, err := runVCSGit(ctx, root, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return output
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "--quiet", "--object-format=sha1")
	write("existing.txt", "staged\n")
	run("add", "--", "existing.txt")
	run("update-index", "--split-index")
	write("existing.txt", "dirty initially\n")
	write(".git/info/exclude", "excluded.txt\n")
	write("excluded.txt", "private\n")
	write("large.txt", strings.Repeat("a", 2*1024*1024+1))
	index := filepath.Join(root, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	checkout := locateSnapshots(ctx, state, root)
	start, err := checkout.capture(ctx)
	if err != nil {
		t.Fatal(err)
	}
	write("generated.txt", "generated\n")
	end, err := checkout.capture(ctx)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(index)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("snapshot modified the real index: %v", err)
	}

	// Earlier trees can be compared by another daemon with the same state.
	reopened := locateSnapshots(ctx, state, root)
	files, err := reopened.files(ctx, start, end)
	if err != nil || !slices.Equal(files, []string{"generated.txt"}) {
		t.Fatalf("snapshot paths = %q (%v)", files, err)
	}
	diff, err := reopened.diff(ctx, start, end, vcsFullContext)
	if err != nil || len(diff) != 1 || diff[0].Status != "added" || !strings.Contains(diff[0].Patch, "+generated\n") {
		t.Fatalf("snapshot diff = %+v (%v)", diff, err)
	}
	tree, err := runVCSGit(ctx, reopened.repo, "ls-tree", "--name-only", end)
	if err != nil || tree != "existing.txt\ngenerated.txt\n" {
		t.Fatalf("unexpected snapshot paths %#v (%v)", tree, err)
	}
	initial, err := runVCSGit(ctx, reopened.repo, "show", start+":existing.txt")
	if err != nil || initial != "dirty initially\n" {
		t.Fatalf("initial tree ignored worktree bytes: %q (%v)", initial, err)
	}
}
