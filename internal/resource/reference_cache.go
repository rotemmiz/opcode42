package resource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"github.com/rotemmiz/opcode42/internal/filelock"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

const referenceRefreshInterval = 24 * time.Hour

// ReferenceCache materializes Git references shared by locations on this daemon.
type ReferenceCache struct {
	Directory string
	lifetime  context.Context
	pending   singleflight.Group
	slots     *semaphore.Weighted
}

// NewReferenceCache uses the stock repository directory so existing checkouts can be reused.
func NewReferenceCache(ctx context.Context) *ReferenceCache {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, _ := os.UserHomeDir()
		data = filepath.Join(home, ".local", "share")
	}
	directory := filepath.Join(data, "opencode", "repos")
	if absolute, err := filepath.Abs(directory); err == nil {
		directory = absolute
	}
	return &ReferenceCache{Directory: directory, lifetime: ctx, slots: semaphore.NewWeighted(4)}
}

// Ensure clones a missing reference or refreshes an existing checkout once per day.
func (cache *ReferenceCache) Ensure(ctx context.Context, repository ReferenceRepository) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err, _ := cache.pending.Do(repository.key, func() (any, error) {
		if err := cache.slots.Acquire(cache.lifetime, 1); err != nil {
			return nil, err
		}
		defer cache.slots.Release(1)
		ctx, cancel := context.WithTimeout(cache.lifetime, 2*time.Minute)
		defer cancel()
		return nil, cache.ensure(ctx, repository)
	})
	return err
}

func (cache *ReferenceCache) ensure(ctx context.Context, repository ReferenceRepository) error {
	metadata := filepath.Join(filepath.Dir(cache.Directory), "opcode42-reference-refresh")
	if err := os.MkdirAll(metadata, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(cache.Directory, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(cache.Directory)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	name := fmt.Sprintf("%x", sha256.Sum256([]byte(repository.key)))
	stamp, err := os.OpenFile(filepath.Join(metadata, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = stamp.Close() }()
	if err := filelock.Acquire(ctx, stamp); err != nil {
		return err
	}
	if err := root.MkdirAll(filepath.Dir(repository.key), 0o700); err != nil {
		return err
	}
	directory := filepath.Join(root.Name(), repository.key)
	known := existingReferenceRepository(ctx, directory, repository.identity)
	if known {
		if info, err := stamp.Stat(); err == nil && info.Size() != 0 && time.Since(info.ModTime()) < referenceRefreshInterval {
			return nil
		}
	}
	if _, err := stamp.WriteAt([]byte{1}, 0); err != nil {
		return err
	}
	if known {
		return refreshReferenceRepository(ctx, directory, repository.branch)
	}
	staged, err := os.MkdirTemp(filepath.Dir(directory), ".reference-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staged) }()
	arguments := []string{"clone"}
	if repository.branch != "" {
		arguments = append(arguments, "--branch", repository.branch)
	}
	if _, err := referenceGit(ctx, filepath.Dir(directory), append(arguments, "--", repository.remote, staged)...); err != nil {
		return err
	}
	return replaceCacheDirectory(root, repository.key, filepath.Join(filepath.Dir(repository.key), filepath.Base(staged)))
}

func existingReferenceRepository(ctx context.Context, directory, identity string) bool {
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() {
		return false
	}
	root, err := referenceGit(ctx, directory, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil || filepath.Clean(root) != filepath.Clean(resolved) {
		return false
	}
	origin, err := referenceGit(ctx, directory, "config", "--get", "remote.origin.url")
	if err != nil {
		return false
	}
	repository, ok := parseReferenceRepository(origin, "")
	return ok && repository.identity == identity
}

func refreshReferenceRepository(ctx context.Context, directory, branch string) error {
	arguments := []string{"fetch", "--prune", "origin"}
	if branch != "" {
		arguments = append(arguments, "+refs/heads/"+branch+":refs/remotes/origin/"+branch)
	}
	if _, err := referenceGit(ctx, directory, arguments...); err != nil {
		return err
	}
	if branch == "" {
		ref, _ := referenceGit(ctx, directory, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
		branch, _ = strings.CutPrefix(ref, "origin/")
	}
	if branch == "" {
		_, err := referenceGit(ctx, directory, "reset", "--hard", "HEAD")
		return err
	}
	_, err := referenceGit(ctx, directory, "checkout", "--force", "-B", branch, "refs/remotes/origin/"+branch)
	return err
}

func referenceGit(ctx context.Context, directory string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "protocol.ext.allow=never"}, args...)...)
	cmd.Dir = directory
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
	var output bytes.Buffer
	cmd.Stdout = &output
	err := v2shell.RunInProcessGroup(cmd)
	return strings.TrimSpace(output.String()), err
}
