package serverv2

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type vcsInitScope struct {
	Directory string `json:"directory"`
	Worktree  string `json:"worktree"`
	Canonical string `json:"canonical"`
}

func (routes vcsRoutes) initRepository(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	requested := normalizeRequestedDirectory(requestDirectory(r, routes.cwd))
	directory := resolveLocationPath(routes.cwd, requested)
	if !validateWorkspaceDirectory(w, r, requested, directory) {
		return
	}
	provider := "git"
	if value, reason := queryString(r.URL.RawQuery, "provider"); reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "provider", reason))
		return
	} else if value != nil {
		provider = *value
	}
	// VCS initialization changes the project's root and invalidates its live
	// services. Serialize it with other location mutations, including aliases.
	locations := routes.locations
	locations.mutation.Lock()
	defer locations.mutation.Unlock()
	gate := locations.ensureLocationGate(directory)
	gate.Lock()
	defer gate.Unlock()
	ctx := r.Context()
	root := worktree.Resolve(directory)
	if existing, _ := locationVCSRoot(root); existing != "" {
		writeJSON(w, http.StatusConflict, struct {
			apiError
			Resource string `json:"resource"`
		}{apiError{"ConflictError", "Project already has version control"}, existing})
		return
	}
	scope := vcsInitScope{Directory: directory, Worktree: root, Canonical: root}
	registered, initialized, err := routes.initializeVCS(ctx, provider, scope)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "initialize V2 repository", "provider", provider, "error", err)
		writeVCSServiceUnavailable(w, provider, "VCS initialization failed")
		return
	case !registered:
		writeJSON(w, http.StatusBadRequest, struct {
			apiError
			Field string `json:"field"`
		}{apiError{"InvalidRequestError", "Unknown VCS provider"}, "provider"})
		return
	case !initialized:
		writeJSON(w, http.StatusNotImplemented, struct {
			apiError
			ProviderID string `json:"providerID"`
		}{apiError{"VcsInitNotSupportedError", "VCS provider does not support initialization"}, provider})
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	resolved := resolveLocationProject(ctx, root)
	if resolved.VCS == "" {
		writeVCSServiceUnavailable(w, provider, "VCS initialization failed")
		return
	}
	fresh, err := routes.projects.RecordInitializedVCS(ctx, project.Discovered{
		ID: resolved.ID, Directory: resolved.Directory, Canonical: resolved.Canonical, VCS: resolved.VCS,
	})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if fresh {
		previous := locationID("", resolved.Directory)
		if previous == resolved.ID {
			previous = "global"
		}
		routes.events.publishSession("worktree.resolved", 0, 1, directory, map[string]string{
			"projectID": resolved.ID, "directory": resolved.Directory, "previous": previous,
		}, resolved.ID, time.Now().UnixMilli())
	}
	locations.invalidate(directory)
	routes.events.publishVolatile("worktree.updated", directory, map[string]string{"projectID": resolved.ID})
	w.WriteHeader(http.StatusNoContent)
}

func (routes vcsRoutes) initializeVCS(ctx context.Context, provider string, scope vcsInitScope) (registered, initialized bool, err error) {
	plugins := routes.locations.plugins
	if plugins.host != nil {
		workers, err := plugins.host.Load(ctx, scope.Directory, plugins.callbacks(scope.Directory))
		if err != nil {
			return false, false, err
		}
		for _, worker := range slices.Backward(workers) {
			registered, initialized, err := worker.InitializeVCS(ctx, provider, scope)
			if registered || err != nil {
				return registered, initialized, err
			}
		}
	}
	switch provider {
	case "git":
		return true, true, locationGitCommand(ctx, scope.Worktree, "init").Run()
	case "hg":
		return true, true, locationHgCommand(ctx, scope.Worktree, "init").Run()
	default:
		return false, false, nil
	}
}
