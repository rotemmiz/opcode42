package serverv2

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/worktree"
)

type assistantSnapshot struct {
	Start string    `json:"start"`
	End   string    `json:"end,omitempty"`
	Files *[]string `json:"files,omitempty"`
}

type snapshotCheckout struct {
	root       string
	repo       string
	scope      string
	format     string
	objects    string
	index      string
	cachedTree *snapshotIndexTree
}

type snapshotIndexTree struct {
	repo   string
	digest [sha256.Size]byte
	tree   string
}

func locateSnapshots(ctx context.Context, state, directory string) snapshotCheckout {
	if state == "" {
		return snapshotCheckout{}
	}
	directory = worktree.Resolve(directory)
	root, format, objects, index, err := snapshotGitPaths(ctx, directory)
	if err != nil || !filepath.IsAbs(root) {
		return snapshotCheckout{}
	}
	root = filepath.Clean(root)
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(root)))
	scope, inside := containedWorkspacePath(root, directory)
	if !inside {
		return snapshotCheckout{}
	}
	return snapshotCheckout{root: root, repo: filepath.Join(state, key), scope: filepath.ToSlash(scope),
		format: format, objects: objects, index: index}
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
	if _, err := runVCSGit(ctx, dir, "init", "--bare", "--template=", "--object-format="+checkout.format, "."); err != nil {
		return fmt.Errorf("initialize snapshot objects: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(checkout.objects+"\n"), 0o600); err != nil {
		return err
	}
	index := filepath.Join(dir, "index")
	needsGit, err := copySnapshotIndex(index, checkout.index, checkout.format)
	if err != nil {
		return err
	}
	if needsGit {
		// Query the copied index so a live-index write cannot change the base
		// selected for this snapshot.
		command := locationGitCommand(ctx, checkout.root, vcsGitArguments("rev-parse", "--path-format=absolute", "--shared-index-path")...)
		command.Env = append(command.Env, "GIT_INDEX_FILE="+index)
		shared, err := command.Output()
		if err != nil {
			return err
		}
		if path := strings.TrimSuffix(string(shared), "\n"); path != "" {
			if _, err := copySnapshotIndex(filepath.Join(dir, filepath.Base(path)), path, ""); err != nil {
				return err
			}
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

const snapshotIndexBuffer = 128 * 1024

// A checksummed index without Git's "link" extension has no shared base.
func snapshotIndexNeedsGit(reader io.Reader, size int64, format string) (bool, error) {
	var header [12]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return false, err
	}
	if !bytes.HasPrefix(header[:], []byte("DIRC")) {
		return true, nil
	}
	version := binary.BigEndian.Uint32(header[4:8])
	if version < 2 || version > 4 {
		return true, nil
	}
	var digest hash.Hash
	switch format {
	case "sha1":
		digest = sha1.New()
	case "sha256":
		digest = sha256.New()
	default:
		return true, nil
	}
	remaining := size - int64(len(header)+digest.Size())
	if remaining < 0 {
		return true, nil
	}
	_, _ = digest.Write(header[:])
	const link = "link"
	const overlap = len(link) - 1
	buffer := make([]byte, int(min(remaining, snapshotIndexBuffer))+overlap)
	copy(buffer, header[len(header)-overlap:])
	for remaining > 0 {
		chunk := buffer[overlap : overlap+int(min(remaining, snapshotIndexBuffer))]
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return false, err
		}
		bytesRead := buffer[:overlap+len(chunk)]
		if bytes.Contains(bytesRead, []byte(link)) {
			return true, nil
		}
		_, _ = digest.Write(chunk)
		// A marker can straddle successive chunks.
		copy(buffer, bytesRead[len(bytesRead)-overlap:])
		remaining -= int64(len(chunk))
	}
	var checksum [sha256.Size]byte
	if _, err := io.ReadFull(reader, checksum[:digest.Size()]); err != nil {
		return false, err
	}
	// A file changed in place while copying must be checked by Git.
	var extra [1]byte
	if _, err := io.ReadFull(reader, extra[:]); err != io.EOF {
		return true, err
	}
	return !bytes.Equal(checksum[:digest.Size()], digest.Sum(nil)), nil
}

func snapshotGitPaths(ctx context.Context, directory string) (root, format, objects, index string, err error) {
	metadata, err := runVCSGit(ctx, directory, "rev-parse", "--show-toplevel", "--show-object-format", "--path-format=absolute", "--git-path", "objects", "--git-path", "index")
	if err != nil {
		return "", "", "", "", err
	}
	lines := strings.Split(strings.TrimSuffix(metadata, "\n"), "\n")
	if len(lines) == 4 && lines[1] != "" && lines[2] != "" && lines[3] != "" {
		return lines[0], lines[1], lines[2], lines[3], nil
	}

	// Git does not quote these paths, so embedded newlines need separate queries.
	root = vcsGitWorktree(ctx, directory)
	if root == "" {
		return "", "", "", "", errors.New("missing snapshot worktree from git rev-parse")
	}
	formatAndObjects, err := runVCSGit(ctx, root, "rev-parse", "--show-object-format", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", "", "", "", err
	}
	format, objects, _ = strings.Cut(strings.TrimSuffix(formatAndObjects, "\n"), "\n")
	index, err = runVCSGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-path", "index")
	return root, format, objects, strings.TrimSuffix(index, "\n"), err
}

// Check the same bytes copied into the private index. A shared base has
// already been selected by Git and only needs to be copied.
func copySnapshotIndex(to, from, format string) (needsGit bool, err error) {
	source, err := os.Open(from)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = source.Close() }()
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, target.Close()) }()
	if format != "" {
		info, err := source.Stat()
		if err != nil {
			return false, err
		}
		needsGit, err = snapshotIndexNeedsGit(io.TeeReader(source, target), info.Size(), format)
		if err == nil && !needsGit {
			return false, nil
		}
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return false, err
		}
		needsGit = true
	}
	_, err = io.Copy(target, source)
	return needsGit, err
}

// snapshotIndexDigest hashes the same bytes copied to a private index.
// An empty copyPath hashes the updated index without making another copy.
func snapshotIndexDigest(path, copyPath string) (digest [sha256.Size]byte, err error) {
	source, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) && copyPath != "" {
		return sha256.Sum256(nil), nil
	}
	if err != nil {
		return digest, err
	}
	defer func() { _ = source.Close() }()

	sum := sha256.New()
	var destination io.Writer = sum
	if copyPath != "" {
		file, openErr := os.OpenFile(copyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if openErr != nil {
			return digest, openErr
		}
		defer func() { err = errors.Join(err, file.Close()) }()
		destination = io.MultiWriter(file, sum)
	}
	var bufferSize int64 = 32 * 1024
	if info, err := source.Stat(); err == nil {
		bufferSize = max(1, min(bufferSize, info.Size()))
	}
	// Hide File.WriteTo so io.CopyBuffer honors the small-index buffer size.
	if _, err := io.CopyBuffer(destination, struct{ io.Reader }{source}, make([]byte, bufferSize)); err != nil {
		return digest, err
	}
	return [sha256.Size]byte(sum.Sum(nil)), nil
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
	digest, err := snapshotIndexDigest(filepath.Join(checkout.repo, "index"), index)
	if err != nil {
		return "", err
	}
	cached := checkout.cachedTree
	scope := ":(literal)" + checkout.scope
	changes, err := checkout.command(ctx, index, "ls-files", "-t", "--modified", "--others", "--exclude-standard", "-z", "--", scope).Output()
	if err != nil {
		return "", fmt.Errorf("list changed snapshot files: %w", err)
	}
	var dirty, extra []string
	var paths strings.Builder
	for _, change := range splitSnapshotPaths(changes) {
		tag, path, _ := strings.Cut(change, " ")
		switch tag {
		case "C", "R":
			dirty = append(dirty, path)
		case "?":
			extra = append(extra, path)
		default:
			return "", fmt.Errorf("unexpected snapshot file status %q", tag)
		}
		paths.WriteString(path)
		paths.WriteByte(0)
	}
	ignored, err := checkout.ignored(ctx, paths.String())
	if err != nil {
		return "", fmt.Errorf("filter ignored snapshot files: %w", err)
	}
	var update, remove strings.Builder
	for _, path := range dirty {
		if ignored[path] {
			remove.WriteString(path + "\x00")
		} else {
			update.WriteString(path + "\x00")
		}
	}
	for _, path := range extra {
		pathOnDisk := filepath.Join(checkout.root, filepath.FromSlash(path))
		if _, internal := containedWorkspacePath(filepath.Dir(checkout.repo), pathOnDisk); internal || ignored[path] {
			continue
		}
		info, err := os.Lstat(pathOnDisk)
		if err == nil && (!info.Mode().IsRegular() || info.Size() <= 2*1024*1024) {
			update.WriteString(strings.TrimSuffix(path, "/") + "\x00")
		}
	}
	// Fresh scans must be clean and the copied index must still be the one
	// that produced this tree. Another capture may have published a new index.
	if cached != nil && remove.Len() == 0 && update.Len() == 0 &&
		cached.repo == checkout.repo && cached.digest == digest {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return cached.tree, nil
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
	result := strings.TrimSpace(string(tree))
	var nextTree snapshotIndexTree
	if cached != nil {
		// write-tree can update the cached tree extension in the index.
		if writtenDigest, err := snapshotIndexDigest(index, ""); err == nil {
			nextTree = snapshotIndexTree{repo: checkout.repo, digest: writtenDigest, tree: result}
		}
	}
	// Publish the completed index. Each capture has its own index so overlapping
	// captures never share Git's index.lock or mutate the user's staging area.
	if err := os.Rename(index, filepath.Join(checkout.repo, "index")); err != nil {
		return "", err
	}
	if nextTree.tree != "" {
		*cached = nextTree
	}
	return result, nil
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
	cfg, err := step.turn.runtime.writer.config.v2Loader().Load(step.turn.directory())
	if err != nil || cfg["snapshots"] == false {
		return
	}
	checkout.cachedTree = step.turn.snapshotTree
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
