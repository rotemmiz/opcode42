package serverv2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

func (routes *worktreeRoutes) finishWorktreeCreate(w http.ResponseWriter, r *http.Request, info project.Info,
	strategy worktreeStrategy, source, directory string, unlock func(),
) {
	var script string
	if info.Commands != nil && info.Commands.Start != nil {
		script = strings.TrimSpace(*info.Commands.Start)
	}
	var created os.FileInfo
	if script != "" {
		created, _ = os.Stat(directory)
	}
	// The script can call the daemon. Release the mutation and location locks
	// once the checkout is recorded, before waiting for the script.
	unlock()
	releaseLocation(r.Context())
	if script == "" {
		writeJSON(w, http.StatusOK, worktreeResult{Directory: directory})
		return
	}
	if err := runWorktreeStart(r.Context(), script, source, directory); err != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		if cleanupErr := routes.removeFailedWorktree(ctx, info.ID, strategy, source, directory, created); cleanupErr != nil {
			slog.ErrorContext(ctx, "remove checkout after failed worktree start", "directory", directory, "error", cleanupErr)
		}
		writeWorktreeError(w, err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, worktreeResult{Directory: directory})
}

func runWorktreeStart(ctx context.Context, script, source, directory string) error {
	cmd := exec.CommandContext(ctx, "bash", "-lc", script)
	cmd.Dir = directory
	cmd.Env = append(cmd.Environ(), "OPENCODE_WORKTREE_BASE="+source, "OPENCODE_WORKTREE_PATH="+directory)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := v2shell.RunInProcessGroup(cmd)
	if err == nil {
		return nil
	}
	status := ""
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() >= 0 {
		status = fmt.Sprintf(" (exit %d)", exit.ExitCode())
	}
	detail := strings.TrimSpace(strings.ToValidUTF8(stderr.String(), "\uFFFD"))
	if detail == "" && status == "" {
		detail = err.Error()
	}
	message := "Command failed" + status + ": " + strings.Join(cmd.Args, " ")
	if detail != "" {
		message += ": " + detail
	}
	return errors.New(message)
}

func (routes *worktreeRoutes) removeFailedWorktree(ctx context.Context, projectID string, strategy worktreeStrategy, source, directory string, created os.FileInfo) error {
	routes.mu.Lock()
	defer routes.mu.Unlock()
	current, err := os.Stat(directory)
	if err == nil && (created == nil || !os.SameFile(created, current)) {
		return errors.New("checkout was replaced before startup cleanup")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if strategy.plugin == nil {
		_, err = runVCSGit(ctx, source, "worktree", "remove", "--force", "--", directory)
	} else {
		_, err = strategy.call(ctx, "remove", worktreeRemoval{Directory: directory, Force: true})
	}
	if err != nil {
		return err
	}
	changed, err := routes.catalog.RemoveWorktree(ctx, projectID, directory)
	if changed {
		routes.worktreeChanged(projectID)
	}
	return err
}
