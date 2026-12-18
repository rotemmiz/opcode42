package serverv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rotemmiz/opcode42/internal/worktree"
)

func TestSnapshotIndexProbeStreamsSplitMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index")
	const boundary = 12 + snapshotIndexBuffer
	data := make([]byte, boundary+2)
	copy(data, "DIRC\x00\x00\x00\x02")
	for _, marker := range []string{"noop", "link"} {
		copy(data[boundary-2:], marker)
		sum := sha256.Sum256(data)
		content := append(data, sum[:]...)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		target := path + "-" + marker
		needsGit, err := copySnapshotIndex(target, path, "sha256")
		if err != nil || needsGit != (marker == "link") {
			t.Fatalf("probe with %q at a chunk boundary returned %t, %v", marker, needsGit, err)
		}
		copied, err := os.ReadFile(target)
		if err != nil || !bytes.Equal(copied, content) {
			t.Fatalf("copy with %q at a chunk boundary did not preserve the index: %v", marker, err)
		}
	}
}

func TestSnapshotGitPathsPreserveNewlinesInIndex(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	root := worktree.Resolve(t.TempDir())
	if _, err := runVCSGit(t.Context(), root, "init", "--quiet", "--object-format=sha1"); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "nested")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"custom-index", "index with\na newline"} {
		t.Setenv("GIT_INDEX_FILE", name)
		worktree, format, objects, index, err := snapshotGitPaths(t.Context(), directory)
		if err != nil || worktree != root || format != "sha1" || objects != filepath.Join(root, ".git", "objects") ||
			index != filepath.Join(root, name) {
			t.Fatalf("snapshot metadata = (%q, %q, %q, %q, %v)", worktree, format, objects, index, err)
		}
	}
}

func TestSessionSnapshotDoesNotPublishCorruptIndex(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	root := worktree.Resolve(t.TempDir())
	ctx := t.Context()
	if _, err := runVCSGit(ctx, root, "init", "--quiet", "--object-format=sha1"); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(root, ".git", "index")
	if err := os.WriteFile(index, []byte("corrupt index data"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkout := locateSnapshots(ctx, t.TempDir(), root)
	if err := checkout.init(ctx); err == nil {
		t.Fatal("snapshot accepted a corrupt index")
	}
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if _, err := checkout.capture(ctx); err != nil {
		t.Fatalf("capture after repairing the real index: %v", err)
	}
}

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
	write("deleted.txt", "staged\n")
	write("ignored-tracked.txt", "staged\n")
	run("add", "--", "existing.txt", "deleted.txt", "ignored-tracked.txt")
	run("update-index", "--split-index")
	write("existing.txt", "dirty initially\n")
	if err := os.Remove(filepath.Join(root, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	write(".git/info/exclude", "excluded.txt\nignored-tracked.txt\n")
	write("ignored-tracked.txt", "modified after being ignored\n")
	write("excluded.txt", "private\n")
	write("large.txt", strings.Repeat("a", 2*1024*1024+1))
	index := filepath.Join(root, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	checkout := locateSnapshots(ctx, state, root)
	checkout.cachedTree = new(snapshotIndexTree)
	start, err := checkout.capture(ctx)
	if err != nil {
		t.Fatal(err)
	}
	privateIndex := filepath.Join(checkout.repo, "index")
	firstIndex, err := os.Stat(privateIndex)
	if err != nil {
		t.Fatal(err)
	}
	if repeated, err := checkout.capture(ctx); err != nil || repeated != start {
		t.Fatalf("unchanged snapshot = %q (%v), want %q", repeated, err, start)
	}
	if repeatedIndex, err := os.Stat(privateIndex); err != nil || !os.SameFile(firstIndex, repeatedIndex) {
		t.Fatalf("unchanged snapshot replaced the private index: %v", err)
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
	write("generated.txt", "another capture\n")
	replacement, err := reopened.capture(ctx)
	if err != nil || replacement == end {
		t.Fatalf("second snapshot did not update the index: %q (%v)", replacement, err)
	}
	if refreshed, err := checkout.capture(ctx); err != nil || refreshed != replacement {
		t.Fatalf("snapshot after index replacement = %q (%v), want %q", refreshed, err, replacement)
	}
	if _, err := reopened.restore(ctx, snapshotRestore{"generated.txt": start}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "generated.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("generated path survived revert: %v", err)
	}
	if _, err := reopened.restore(ctx, snapshotRestore{"generated.txt": end}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "generated.txt"))
	if err != nil || string(data) != "generated\n" {
		t.Fatalf("clear did not restore generated bytes: %q (%v)", data, err)
	}
	if _, err := reopened.restore(ctx, snapshotRestore{".git/index": start}); err == nil {
		t.Fatal("restore accepted a Git metadata path")
	}
	lostFile := snapshotRestore{"large.txt": start, "missing.txt": strings.Repeat("f", 40)}
	if err := reopened.withRestore(ctx, end, lostFile, func() error {
		t.Error("restore committed with an unavailable tree")
		return nil
	}); err == nil {
		t.Fatal("restore accepted an unavailable tree")
	}
	info, err := os.Stat(filepath.Join(root, "large.txt"))
	if err != nil || info.Size() != 2*1024*1024+1 {
		t.Fatalf("failed restore changed the uncaptured file: %v", err)
	}

	after, err = os.ReadFile(index)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("restore modified the real index: %v", err)
	}
}
