package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type worktreeStrategy struct {
	id     string
	plugin *pluginbridge.V2Plugin
}

func (routes *worktreeRoutes) strategies(ctx context.Context, canonical string) ([]worktreeStrategy, error) {
	strategies := []worktreeStrategy{{id: "git"}}
	if routes.plugins == nil || routes.plugins.host == nil {
		return strategies, nil
	}
	plugins := routes.plugins
	holdLocation(ctx, canonical)
	activated, err := plugins.host.Load(ctx, canonical, plugins.callbacks(canonical))
	if err != nil {
		return nil, err
	}
	for _, plugin := range activated {
		for _, id := range plugin.Worktrees() {
			strategies = slices.DeleteFunc(strategies, func(s worktreeStrategy) bool { return s.id == id })
			strategies = append(strategies, worktreeStrategy{id: id, plugin: plugin})
		}
	}
	return strategies, nil
}

func (strategy worktreeStrategy) call(ctx context.Context, operation string, input any) (json.RawMessage, error) {
	return strategy.plugin.Call(ctx, "worktree."+strategy.id+"."+operation, input)
}

func (strategy worktreeStrategy) writeError(w http.ResponseWriter, operation string, err error) {
	message, force, typed := pluginbridge.V2WorktreeFailure(err)
	if typed {
		writeWorktreeError(w, message, force)
		return
	}
	writeWorktreeError(w, fmt.Sprintf("Worktree strategy %s failed to %s: %s", strategy.id, operation, message), nil)
}

type worktreeResult struct {
	Directory string `json:"directory"`
}

type worktreeRemoval struct {
	Directory string `json:"directory"`
	Force     bool   `json:"force"`
}

func (routes *worktreeRoutes) createPluginWorktree(w http.ResponseWriter, r *http.Request, info project.Info, checkouts []project.Checkout, strategy worktreeStrategy, source, directory string, branch *string, unlock func()) {
	// A disconnected caller must not leave a successful plugin checkout unrecorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 35*time.Second)
	defer cancel()
	input := struct {
		Directory       string  `json:"directory"`
		SourceDirectory string  `json:"sourceDirectory"`
		Branch          *string `json:"branch,omitempty"`
	}{directory, source, branch}
	raw, err := strategy.call(ctx, "create", input)
	if err != nil {
		strategy.writeError(w, "create", err)
		return
	}
	var result worktreeResult
	if err := json.Unmarshal(raw, &result); err != nil || !filepath.IsAbs(result.Directory) {
		writeWorktreeError(w, "Worktree strategy returned an invalid directory", nil)
		return
	}
	result.Directory = worktree.Resolve(result.Directory)
	if !isWorktreeDirectory(result.Directory) {
		writeWorktreeError(w, "Worktree directory unavailable: "+result.Directory, nil)
		return
	}
	if slices.ContainsFunc(checkouts, func(row project.Checkout) bool {
		_, contains := containedWorkspacePath(result.Directory, row.Directory)
		return contains
	}) {
		writeWorktreeError(w, "Invalid worktree directory: "+result.Directory, nil)
		return
	}
	if err := routes.recordWorktree(ctx, info.ID, result.Directory, strategy.id); err != nil {
		if result.Directory == directory {
			recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_, cleanupErr := strategy.call(recovery, "remove", worktreeRemoval{Directory: directory})
			err = errors.Join(err, cleanupErr)
		}
		writeUnexpected(w, r, err)
		return
	}
	routes.finishWorktreeCreate(w, r, info, strategy, source, result.Directory, unlock)
}

func (routes *worktreeRoutes) remove(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ProjectID string `json:"projectID"`
		Directory string `json:"directory"`
		Force     bool   `json:"force"`
	}
	if !decodeMutation(w, r, "worktreeRemove", &request) {
		return
	}
	routes.mu.Lock()
	defer routes.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 35*time.Second)
	defer cancel()
	info, err := routes.catalog.Get(ctx, request.ProjectID)
	if err != nil {
		writeProjectLookupError(w, r, err)
		return
	}
	directory := worktree.Resolve(resolveLocationPath(info.Canonical, request.Directory))
	if !isWorktreeDirectory(directory) {
		writeWorktreeError(w, "Worktree directory unavailable: "+directory, nil)
		return
	}
	checkouts, err := routes.catalog.Worktrees(ctx, info.ID)
	if err != nil {
		writeProjectLookupError(w, r, err)
		return
	}
	index := slices.IndexFunc(checkouts, func(row project.Checkout) bool { return row.Directory == directory })
	if index == -1 || checkouts[index].Strategy == "" || directory == info.Canonical {
		writeWorktreeError(w, "Invalid worktree directory: "+directory, nil)
		return
	}
	if !isWorktreeDirectory(info.Canonical) {
		if !discardWorktree(w, directory, request.Force) {
			return
		}
	} else {
		strategies, err := routes.strategies(ctx, info.Canonical)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		id := checkouts[index].Strategy
		selected := slices.IndexFunc(strategies, func(strategy worktreeStrategy) bool { return strategy.id == id })
		if selected == -1 {
			writeWorktreeError(w, "Worktree strategy unavailable: "+id, nil)
			return
		}
		strategy := strategies[selected]
		if strategy.plugin == nil {
			if !removeGitWorktree(ctx, w, info.ID, directory, request.Force) {
				return
			}
		} else if _, err := strategy.call(ctx, "remove", worktreeRemoval{directory, request.Force}); err != nil {
			strategy.writeError(w, "remove", err)
			return
		}
	}
	changed, err := routes.catalog.RemoveWorktree(ctx, info.ID, directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if changed {
		routes.worktreeChanged(info.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func removeGitWorktree(ctx context.Context, w http.ResponseWriter, projectID, directory string, force bool) bool {
	found := resolveLocationProject(ctx, directory)
	if err := ctx.Err(); err != nil {
		writeWorktreeError(w, err.Error(), nil)
		return false
	}
	if found.VCS != "git" {
		// A failed Git command alone cannot establish that the checkout lost its repository.
		if _, err := os.Lstat(filepath.Join(directory, ".git")); !errors.Is(err, os.ErrNotExist) {
			writeWorktreeError(w, "Cannot verify the Git worktree at "+directory, nil)
			return false
		}
		return discardWorktree(w, directory, force)
	}
	if found.ID != projectID || found.Directory != directory || found.Canonical == directory {
		writeWorktreeError(w, "Invalid worktree directory: "+directory, nil)
		return false
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--", directory)
	command := locationGitCommand(ctx, found.Canonical, vcsGitArguments(args...)...)
	if output, err := command.CombinedOutput(); err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			writeWorktreeError(w, err.Error(), nil)
			return false
		}
		lower := strings.ToLower(message)
		writeWorktreeError(w, message, new(strings.Contains(lower, "contains modified or untracked files") || strings.Contains(lower, "is dirty")))
		return false
	}
	return true
}

func discardWorktree(w http.ResponseWriter, directory string, force bool) bool {
	if !force {
		writeWorktreeError(w, "Cannot check "+directory+" for changes because its repository is missing", new(true))
		return false
	}
	if err := os.RemoveAll(directory); err != nil {
		writeWorktreeError(w, err.Error(), nil)
		return false
	}
	return true
}

func (routes *worktreeRoutes) refresh(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ProjectID string `json:"projectID"`
	}
	if !decodeMutation(w, r, "worktreeRefresh", &request) {
		return
	}
	routes.mu.Lock()
	defer routes.mu.Unlock()
	ctx := r.Context()
	info, err := routes.catalog.Get(ctx, request.ProjectID)
	if err != nil {
		writeProjectLookupError(w, r, err)
		return
	}
	checkouts, err := routes.catalog.Worktrees(ctx, info.ID)
	if err != nil {
		writeProjectLookupError(w, r, err)
		return
	}
	var roots, missing []string
	if isWorktreeDirectory(info.Canonical) {
		roots = append(roots, info.Canonical)
	}
	for _, row := range checkouts {
		stat, err := os.Stat(row.Directory)
		if errors.Is(err, os.ErrNotExist) || (err == nil && !stat.IsDir()) {
			missing = append(missing, row.Directory)
		} else if err == nil && row.Strategy == "" && row.Directory != info.Canonical {
			roots = append(roots, row.Directory)
		}
	}
	var discoveries []project.Checkout
	if len(roots) > 0 && roots[0] == info.Canonical {
		strategies, err := routes.strategies(ctx, info.Canonical)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		discoveries = discoverWorktrees(ctx, info.ID, roots, strategies)
	}
	changed, err := routes.catalog.ReconcileWorktrees(ctx, info.ID, discoveries, missing)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if changed {
		routes.worktreeChanged(info.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

type worktreeEntry struct {
	Directory string `json:"directory"`
	Type      string `json:"type"`
}

func discoverWorktrees(ctx context.Context, projectID string, roots []string, strategies []worktreeStrategy) []project.Checkout {
	var found []project.Checkout
	seen := map[string]bool{}
	for _, root := range roots {
		for _, strategy := range slices.Backward(strategies) {
			entries, err := strategy.list(ctx, root)
			if err != nil {
				slog.DebugContext(ctx, "V2 worktree discovery failed", "directory", root, "strategy", strategy.id, "error", err)
				continue
			}
			for _, item := range entries {
				if !filepath.IsAbs(item.Directory) || (item.Type != "root" && item.Type != "worktree") {
					continue
				}
				directory := worktree.Resolve(item.Directory)
				if seen[directory] || !isWorktreeDirectory(directory) ||
					(strategy.plugin == nil && !isGitProjectRoot(ctx, directory, projectID)) {
					continue
				}
				seen[directory] = true
				checkout := project.Checkout{Directory: directory}
				if item.Type == "worktree" {
					checkout.Strategy = strategy.id
				}
				found = append(found, checkout)
			}
		}
	}
	// Rows inserted together by the reference share a timestamp and sort by path.
	slices.SortFunc(found, func(a, b project.Checkout) int { return strings.Compare(b.Directory, a.Directory) })
	return found
}

func (strategy worktreeStrategy) list(ctx context.Context, directory string) ([]worktreeEntry, error) {
	if strategy.plugin != nil {
		raw, err := strategy.call(ctx, "list", directory)
		if err != nil {
			return nil, err
		}
		var entries []worktreeEntry
		err = json.Unmarshal(raw, &entries)
		return entries, err
	}
	dump, err := runVCSGit(ctx, directory, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var entries []worktreeEntry
	for field := range strings.SplitSeq(dump, "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok {
			kind := "worktree"
			if len(entries) == 0 {
				kind = "root"
			}
			entries = append(entries, worktreeEntry{path, kind})
		}
	}
	return entries, nil
}

func isGitProjectRoot(ctx context.Context, dir, projectID string) bool {
	found := resolveLocationProject(ctx, dir)
	return found.VCS == "git" && found.Directory == dir && found.ID == projectID
}

func isWorktreeDirectory(directory string) bool {
	info, err := os.Stat(directory)
	return err == nil && info.IsDir()
}

func (routes *worktreeRoutes) worktreeChanged(projectID string) {
	routes.events.publishVolatile("worktree.updated", "", map[string]string{"projectID": projectID})
}
