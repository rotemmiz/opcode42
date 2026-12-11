package serverv2

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type snapshotRestore map[string]string

func (checkout snapshotCheckout) restore(ctx context.Context, files snapshotRestore) (changed bool, err error) {
	if len(files) == 0 {
		return changed, nil
	}
	if checkout.repo == "" {
		return changed, errors.New("missing snapshot repository")
	}
	root, err := os.OpenRoot(checkout.root)
	if err != nil {
		return changed, err
	}
	defer func() { _ = root.Close() }()
	groups := map[string][]string{}
	var absent []string
	for _, path := range slices.Sorted(maps.Keys(files)) {
		tree := files[path]
		name, err := filepath.Localize(path)
		if err != nil || name == "." || snapshotGitPath(path) || !vcsGitObjectID.MatchString(tree) {
			return changed, fmt.Errorf("invalid snapshot restore path or tree for %q", path)
		}
		if err := checkRestoreParents(root, name); err != nil {
			return changed, err
		}
		entry, err := checkout.restoreEntry(ctx, tree, path)
		if err != nil {
			return changed, fmt.Errorf("read snapshot path %q: %w", path, err)
		}
		switch {
		case entry == "" || strings.HasPrefix(entry, "040000 "):
			absent = append(absent, name)
		case strings.HasPrefix(entry, "160000 "):
			// A submodule's checkout belongs to its own repository.
			continue
		default:
			groups[tree] = append(groups[tree], path)
		}
	}
	index, err := os.MkdirTemp(checkout.repo, "restore-")
	if err != nil {
		return changed, err
	}
	defer func() { _ = os.RemoveAll(index) }()
	// Remove descendants first. Remove never recursively deletes unrelated files
	// that appeared under a path after the captured step.
	slices.SortFunc(absent, func(a, b string) int { return strings.Compare(b, a) })
	for _, name := range absent {
		if err := root.Remove(name); err == nil {
			changed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return changed, fmt.Errorf("remove snapshot path %q: %w", name, err)
		}
	}
	for _, tree := range slices.Sorted(maps.Keys(groups)) {
		var paths strings.Builder
		for _, path := range groups[tree] {
			info, err := root.Lstat(filepath.FromSlash(path))
			if err == nil && info.IsDir() {
				if err := root.Remove(filepath.FromSlash(path)); err != nil {
					return changed, fmt.Errorf("replace snapshot path %q: %w", path, err)
				}
				changed = true
			}
			paths.WriteString(":(literal)" + path + "\x00")
		}
		command := checkout.command(ctx, filepath.Join(index, "index"), "checkout", tree, "--pathspec-from-file=-", "--pathspec-file-nul")
		command.Stdin = strings.NewReader(paths.String())
		changed = true
		if err := command.Run(); err != nil {
			return changed, fmt.Errorf("restore snapshot paths: %w", err)
		}
	}
	return changed, nil
}

// Captures omit ignored and oversized untracked files. Refuse to change a
// file unless its preimage is in the tree used for recovery.
func (checkout snapshotCheckout) verifyRestoreImage(ctx context.Context, image, original string, plan, previous snapshotRestore) error {
	if len(plan) == 0 {
		return nil
	}
	root, err := os.OpenRoot(checkout.root)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	paths := slices.Sorted(maps.Keys(plan))
	ignored, err := checkout.ignored(ctx, strings.Join(paths, "\x00")+"\x00")
	if err != nil {
		return err
	}
	for _, path := range paths {
		name, err := filepath.Localize(path)
		if err != nil || name == "." || snapshotGitPath(path) || ignored[path] {
			return fmt.Errorf("cannot restore workspace path %q safely", path)
		}
		entry, err := checkout.restoreEntry(ctx, image, path)
		if err != nil {
			return err
		}
		_, statErr := root.Lstat(name)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		if (statErr == nil) != (entry != "") {
			return fmt.Errorf("workspace path %q has no recoverable snapshot", path)
		}
		if original != "" && previous[path] == "" {
			initial, err := checkout.restoreEntry(ctx, original, path)
			if err != nil {
				return err
			}
			if entry != initial {
				return fmt.Errorf("workspace path %q changed since the revert was staged", path)
			}
		}
	}
	return nil
}

func (checkout snapshotCheckout) restoreEntry(ctx context.Context, tree, path string) (string, error) {
	if !vcsGitObjectID.MatchString(tree) {
		return "", errors.New("invalid snapshot tree")
	}
	return runVCSGit(ctx, checkout.repo, "ls-tree", "-z", tree, "--", ":(literal)"+path)
}

func snapshotGitPath(path string) bool {
	for part := range strings.SplitSeq(path, "/") {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	return false
}

func checkRestoreParents(root *os.Root, name string) error {
	for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
		info, err := root.Lstat(parent)
		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return err
		case !info.IsDir():
			return fmt.Errorf("snapshot path %q has a non-directory parent %q", name, parent)
		}
	}
	return nil
}
