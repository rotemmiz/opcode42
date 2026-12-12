package serverv2

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type assistantSnapshot struct {
	Start string    `json:"start"`
	End   string    `json:"end,omitempty"`
	Files *[]string `json:"files,omitempty"`
}

type snapshotCheckout struct {
	root  string
	repo  string
	scope string
}

func locateSnapshots(ctx context.Context, state, directory string) snapshotCheckout {
	if state == "" {
		return snapshotCheckout{}
	}
	directory = worktree.Resolve(directory)
	root := vcsGitWorktree(ctx, directory)
	if root == "" {
		return snapshotCheckout{}
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(root)))
	scope, inside := containedWorkspacePath(root, directory)
	if !inside {
		return snapshotCheckout{}
	}
	return snapshotCheckout{root: root, repo: filepath.Join(state, key), scope: filepath.ToSlash(scope)}
}

func (checkout snapshotCheckout) init(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(checkout.repo, "HEAD")); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(checkout.repo)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(parent, "init-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	format, err := runVCSGit(ctx, checkout.root, "rev-parse", "--show-object-format")
	if err != nil {
		return err
	}
	if _, err := runVCSGit(ctx, dir, "init", "--bare", "--template=", "--object-format="+strings.TrimSpace(format), "."); err != nil {
		return fmt.Errorf("initialize snapshot objects: %w", err)
	}
	objects, err := runVCSGit(ctx, checkout.root, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(objects), 0o600); err != nil {
		return err
	}
	index, err := runVCSGit(ctx, checkout.root, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return err
	}
	if err := copySnapshotIndex(filepath.Join(dir, "index"), strings.TrimSuffix(index, "\n")); err != nil {
		return err
	}
	shared, err := runVCSGit(ctx, checkout.root, "rev-parse", "--shared-index-path")
	if err != nil {
		return err
	}
	if path := strings.TrimSuffix(shared, "\n"); path != "" {
		if err := copySnapshotIndex(filepath.Join(dir, filepath.Base(path)), resolveLocationPath(checkout.root, path)); err != nil {
			return err
		}
	}
	if err := os.Rename(dir, checkout.repo); err != nil {
		// A concurrent capture may have initialized the same checkout.
		if _, statErr := os.Stat(filepath.Join(checkout.repo, "HEAD")); statErr != nil {
			return err
		}
	}
	return nil
}

func copySnapshotIndex(to, from string) error {
	data, err := os.ReadFile(from)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o600)
}

func (checkout snapshotCheckout) command(ctx context.Context, index string, args ...string) *exec.Cmd {
	options := []string{"--git-dir=" + checkout.repo, "--work-tree=" + checkout.root,
		"-c", "core.autocrlf=false", "-c", "core.filemode=true", "-c", "core.symlinks=true", "-c", "core.splitIndex=false"}
	command := locationGitCommand(ctx, checkout.root, vcsGitArguments(append(options, args...)...)...)
	command.Env = append(command.Env, "GIT_INDEX_FILE="+index, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	return command
}

func (checkout snapshotCheckout) ignored(ctx context.Context, paths string) (map[string]bool, error) {
	result := map[string]bool{}
	if paths == "" {
		return result, nil
	}
	command := locationGitCommand(ctx, checkout.root, vcsGitArguments("check-ignore", "--no-index", "--stdin", "-z")...)
	command.Stdin = strings.NewReader(paths)
	output, err := command.Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return nil, err
	}
	for _, path := range splitSnapshotPaths(output) {
		result[path] = true
	}
	return result, nil
}

func splitSnapshotPaths(output []byte) []string {
	if len(output) == 0 {
		return []string{}
	}
	return strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
}

func (checkout snapshotCheckout) capture(ctx context.Context) (string, error) {
	if err := checkout.init(ctx); err != nil {
		return "", err
	}
	scratch, err := os.MkdirTemp(checkout.repo, "index-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	index := filepath.Join(scratch, "index")
	if err := copySnapshotIndex(index, filepath.Join(checkout.repo, "index")); err != nil {
		return "", err
	}
	scope := ":(literal)" + checkout.scope
	dirty, err := checkout.command(ctx, index, "diff-files", "--name-only", "-z", "--", scope).Output()
	if err != nil {
		return "", fmt.Errorf("list modified snapshot files: %w", err)
	}
	extra, err := checkout.command(ctx, index, "ls-files", "--others", "--exclude-standard", "-z", "--", scope).Output()
	if err != nil {
		return "", fmt.Errorf("list new snapshot files: %w", err)
	}
	ignored, err := checkout.ignored(ctx, string(dirty)+string(extra))
	if err != nil {
		return "", fmt.Errorf("filter ignored snapshot files: %w", err)
	}
	var update, remove strings.Builder
	for _, path := range splitSnapshotPaths(dirty) {
		if ignored[path] {
			remove.WriteString(path + "\x00")
		} else {
			update.WriteString(path + "\x00")
		}
	}
	for _, path := range splitSnapshotPaths(extra) {
		pathOnDisk := filepath.Join(checkout.root, filepath.FromSlash(path))
		if _, internal := containedWorkspacePath(filepath.Dir(checkout.repo), pathOnDisk); internal || ignored[path] {
			continue
		}
		info, err := os.Lstat(pathOnDisk)
		if err == nil && (!info.Mode().IsRegular() || info.Size() <= 2*1024*1024) {
			update.WriteString(strings.TrimSuffix(path, "/") + "\x00")
		}
	}
	if remove.Len() != 0 {
		command := checkout.command(ctx, index, "update-index", "--force-remove", "-z", "--stdin")
		command.Stdin = strings.NewReader(remove.String())
		if err := command.Run(); err != nil {
			return "", fmt.Errorf("remove ignored snapshot files: %w", err)
		}
	}
	if update.Len() != 0 {
		command := checkout.command(ctx, index, "update-index", "--add", "--remove", "--replace", "-z", "--stdin")
		command.Stdin = strings.NewReader(update.String())
		if err := command.Run(); err != nil {
			return "", fmt.Errorf("index snapshot files: %w", err)
		}
	}
	tree, err := checkout.command(ctx, index, "write-tree").Output()
	if err != nil {
		return "", fmt.Errorf("write snapshot tree: %w", err)
	}
	// Publish the completed index. Each capture has its own index so overlapping
	// captures never share Git's index.lock or mutate the user's staging area.
	if err := os.Rename(index, filepath.Join(checkout.repo, "index")); err != nil {
		return "", err
	}
	return strings.TrimSpace(string(tree)), nil
}

func (checkout snapshotCheckout) files(ctx context.Context, from, to string) ([]string, error) {
	if from == to {
		return []string{}, nil
	}
	names, err := runVCSGit(ctx, checkout.repo, "diff-tree", "--no-commit-id", "--no-renames", "-r", "-z", "--name-only", from, to, "--")
	if err != nil {
		return nil, err
	}
	ignored, err := checkout.ignored(ctx, names)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(splitSnapshotPaths([]byte(names)), func(path string) bool { return ignored[path] }), nil
}

func (checkout snapshotCheckout) diff(ctx context.Context, from, to string, lines int64, paths ...string) ([]vcsFileDiff, error) {
	if !vcsGitObjectID.MatchString(from) || !vcsGitObjectID.MatchString(to) || checkout.repo == "" {
		return nil, errors.New("missing snapshot objects")
	}
	args := []string{"--raw", "--src-prefix=a/", "--dst-prefix=b/", from + "^{tree}", to + "^{tree}", "--"}
	for _, path := range paths {
		args = append(args, ":(literal)"+path)
	}
	metadata, patch, capped, err := vcsReadGitPatch(ctx, checkout.repo, nil, lines, false, args...)
	if err != nil {
		return nil, err
	}
	items, stats := vcsGitDiffMetadata(metadata)
	patches := vcsGitPatchChunks(patch, items, capped)
	var names strings.Builder
	for _, item := range items {
		names.WriteString(item.File + "\x00")
	}
	ignored, err := checkout.ignored(ctx, names.String())
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(item vcsGitItem) bool { return ignored[item.File] })
	return vcsGitDiffRows(ctx, checkout.repo, from, to, lines, items, stats, patches, capped), nil
}

func (step *promptStep) captureStart(ctx context.Context, fields map[string]any) {
	checkout := locateSnapshots(ctx, step.turn.runtime.snapshotDir, step.turn.directory())
	if checkout.repo == "" {
		return
	}
	cfg, err := config.LoadV2(step.turn.directory())
	if err != nil || cfg["snapshots"] == false {
		return
	}
	tree, err := checkout.capture(ctx)
	if err != nil {
		slog.WarnContext(ctx, "capture initial V2 snapshot", "session", step.turn.row.ID, "error", err)
		return
	}
	step.checkout = checkout
	step.assistant.Snapshot = &assistantSnapshot{Start: tree}
	fields["snapshot"] = tree
}

func (step *promptStep) captureEnd(ctx context.Context, fields map[string]any) {
	snapshot := step.assistant.Snapshot
	if snapshot == nil {
		return
	}
	tree, err := step.checkout.capture(ctx)
	if err == nil {
		var files []string
		files, err = step.checkout.files(ctx, snapshot.Start, tree)
		if err == nil {
			snapshot.End, snapshot.Files = tree, &files
			fields["snapshot"], fields["files"] = tree, files
			return
		}
	}
	slog.WarnContext(ctx, "capture final V2 snapshot", "session", step.turn.row.ID, "error", err)
}
