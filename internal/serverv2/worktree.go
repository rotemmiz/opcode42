package serverv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type worktreeRoutes struct {
	catalog *project.Catalog
	events  *eventFeed
	state   string
	plugins *pluginRoutes
	mu      sync.Mutex
}

type worktreeCreate struct {
	ProjectID string
	From      *string
	Branch    *string
	Directory *string
	Name      *string
}

func (routes *worktreeRoutes) list(w http.ResponseWriter, r *http.Request) {
	id, reason := queryString(r.URL.RawQuery, "projectID")
	if reason != "" {
		reason = "Expected Project.ID"
	} else if id == nil {
		reason = "Missing key"
	}
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "projectID", reason))
		return
	}
	rows, err := routes.catalog.Worktrees(r.Context(), *id)
	if err != nil {
		writeProjectLookupError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (routes *worktreeRoutes) create(w http.ResponseWriter, r *http.Request) {
	var request worktreeCreate
	if !decodeMutation(w, r, "worktreeCreate", &request) {
		return
	}
	routes.mu.Lock()
	unlock := sync.OnceFunc(routes.mu.Unlock)
	defer unlock()
	ctx := r.Context()
	info, err := routes.catalog.Get(ctx, request.ProjectID)
	if err != nil {
		writeProjectLookupError(w, r, err)
		return
	}
	if !isWorktreeDirectory(info.Canonical) {
		writeWorktreeError(w, "Worktree directory unavailable: "+info.Canonical, nil)
		return
	}
	checkouts, err := routes.catalog.Worktrees(ctx, info.ID)
	if err != nil {
		writeProjectLookupError(w, r, err)
		return
	}
	strategies, err := routes.strategies(ctx, info.Canonical)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	selected := strategies[len(strategies)-1]
	source := info.Canonical
	if request.From != nil {
		source = worktree.Resolve(resolveLocationPath(info.Canonical, *request.From))
	}
	if info, err := os.Stat(source); err != nil || !info.IsDir() {
		writeWorktreeError(w, "Worktree directory unavailable: "+source, nil)
		return
	}
	saved := slices.ContainsFunc(checkouts, func(checkout project.Checkout) bool { return checkout.Directory == source })
	if !saved || (selected.plugin == nil && !isGitProjectRoot(ctx, source, info.ID)) {
		writeWorktreeError(w, fmt.Sprintf("Cannot create a worktree from %s: it is not a checkout of this project that supports worktrees, such as a git repository", source), nil)
		return
	}
	if request.Directory != nil && *request.Directory == "" {
		writeUnexpected(w, r, errors.New("worktree destination directory is empty"))
		return
	}
	directory, err := routes.reserveWorktreeDirectory(info, request, selected.plugin == nil)
	if err != nil {
		writeWorktreeError(w, err.Error(), nil)
		return
	}
	if selected.plugin != nil {
		routes.createPluginWorktree(w, r, info, checkouts, selected, source, directory, request.Branch, unlock)
		return
	}
	preserve := false
	defer func() {
		if !preserve {
			_ = os.Remove(directory)
		}
	}()
	args := []string{"worktree", "add", "--detach", "--", directory}
	if request.Branch != nil {
		args = append(args, *request.Branch)
	}
	command := locationGitCommand(ctx, source, vcsGitArguments(args...)...)
	if output, err := command.CombinedOutput(); err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			message = err.Error()
		}
		if _, gitErr := os.Lstat(filepath.Join(directory, ".git")); gitErr == nil {
			if cleanupErr := routes.recoverWorktree(ctx, source, directory, info); cleanupErr != nil {
				message += "\n" + cleanupErr.Error()
			}
		}
		writeWorktreeError(w, message, new(false))
		return
	}

	if err := routes.recordWorktree(ctx, info.ID, directory, selected.id); err != nil {
		writeUnexpected(w, r, errors.Join(err, routes.recoverWorktree(ctx, source, directory, info)))
		return
	}
	preserve = true
	routes.finishWorktreeCreate(w, r, info, selected, source, directory, unlock)
}

func (routes *worktreeRoutes) recordWorktree(ctx context.Context, projectID, directory, strategy string) error {
	if err := routes.catalog.SaveWorktree(ctx, projectID, project.Checkout{Directory: directory, Strategy: strategy}); err != nil {
		return err
	}
	routes.worktreeChanged(projectID)
	return nil
}

func (routes *worktreeRoutes) recoverWorktree(ctx context.Context, source, directory string, info project.Info) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := runVCSGit(recovery, source, "worktree", "remove", "--", directory); err != nil {
		// A hook can leave files behind. Preserve them and keep the
		// successfully registered Git checkout visible in the inventory.
		if isGitProjectRoot(recovery, directory, info.ID) {
			return errors.Join(err, routes.recordWorktree(recovery, info.ID, directory, "git"))
		}
		return err
	}
	return nil
}

func (routes *worktreeRoutes) reserveWorktreeDirectory(info project.Info, request worktreeCreate, reserve bool) (string, error) {
	cfg, err := config.LoadV2(info.Canonical)
	if err != nil {
		return "", err
	}
	options, _ := cfg["worktree"].(map[string]any)
	parent, _ := options["directory"].(string)
	if request.Directory != nil {
		parent = *request.Directory
	}
	if parent == "" {
		if routes.state == "" || !filepath.IsLocal(info.ID) || filepath.Base(info.ID) != info.ID || info.ID == "." {
			return "", errors.New("worktree destination directory is unavailable")
		}
		projectID := []rune(info.ID)
		parent = filepath.Join(routes.state, string(projectID[:min(len(projectID), 6)]))
	}
	parent = resolveLocationPath(info.Canonical, parent)
	name := id.Ascending(id.Job)
	if request.Name != nil {
		name = *request.Name
	}
	if name != "" && !filepath.IsLocal(name) {
		return "", errors.New("worktree name must stay within the destination")
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	parent = worktree.Resolve(parent)
	root, err := os.OpenRoot(parent)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	name = filepath.Clean(name)
	if name == "." {
		name = ""
	}
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return "", err
	}
	for suffix := 1; suffix <= 10; suffix++ {
		candidate := name
		if suffix > 1 {
			candidate = fmt.Sprintf("%s-%d", name, suffix)
		}
		if candidate == "" {
			continue
		}
		if reserve {
			if err := root.Mkdir(candidate, 0o755); err == nil {
				return worktree.Resolve(filepath.Join(parent, candidate)), nil
			} else if !errors.Is(err, os.ErrExist) {
				return "", err
			}
			continue
		}
		if _, err := root.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return worktree.Resolve(filepath.Join(parent, candidate)), nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("worktree destination already exists: %s", filepath.Join(parent, name+"-10"))
}

func writeProjectLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if missing, ok := errors.AsType[*project.NotFoundError](err); ok {
		writeJSON(w, http.StatusNotFound, struct {
			apiError
			ProjectID string `json:"projectID"`
		}{apiError{Tag: "ProjectNotFoundError", Message: "Project not found: " + missing.ProjectID}, missing.ProjectID})
		return
	}
	writeUnexpected(w, r, err)
}

func writeWorktreeError(w http.ResponseWriter, message string, force *bool) {
	type data struct {
		Message       string `json:"message"`
		ForceRequired *bool  `json:"forceRequired"`
	}
	writeJSON(w, http.StatusBadRequest, struct {
		Tag  string `json:"_tag"`
		Name string `json:"name"`
		Data data   `json:"data"`
	}{"WorktreeError", "WorktreeError", data{message, force}})
}
