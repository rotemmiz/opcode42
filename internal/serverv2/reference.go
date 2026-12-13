package serverv2

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"reflect"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
)

type referenceSnapshot struct {
	rows         []resource.Reference
	repositories []resource.ReferenceRepository
}

func (routes *configRoutes) listReferences(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	location, directory, ok := catalogLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	scope, err := routes.location(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if scope.references.Load() == nil {
		scope.reload.Lock()
		if scope.references.Load() == nil {
			scope.references.Store(&referenceSnapshot{rows: []resource.Reference{}})
			if plugins := routes.plugins; plugins != nil && plugins.host != nil {
				if _, err := plugins.host.Start(directory, plugins.callbacks(directory)); err != nil {
					slog.WarnContext(r.Context(), "activate V2 reference plugins", "directory", directory, "error", err)
				}
			}
			routes.changed()
		}
		scope.reload.Unlock()
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, scope.references.Load().rows})
}

func (routes *configRoutes) currentReferences(directory string) []resource.Reference {
	routes.mu.Lock()
	scope := routes.scopes[directory]
	routes.mu.Unlock()
	if scope != nil {
		if snapshot := scope.references.Load(); snapshot != nil {
			return snapshot.rows
		}
	}
	return []resource.Reference{}
}

// reloadReferences runs under the location's configuration lock.
func (routes *configRoutes) reloadReferences(directory string, scope *configLocation, entries []config.Entry) {
	previous := scope.references.Load()
	if previous == nil || scope.ctx.Err() != nil {
		return
	}
	var sources []resource.NamedReference
	if plugins := routes.plugins; plugins != nil && plugins.host != nil {
		for _, plugin := range plugins.host.Current(directory) {
			updated, err := plugin.ApplyReferences(scope.ctx, sources)
			if err != nil {
				slog.Warn("apply V2 plugin references", "directory", directory, "error", err)
				continue
			}
			sources = updated
		}
	}
	sources = resource.ApplyConfigReferences(directory, entries, sources)
	rows, repositories := resource.ResolveReferences(sources, routes.repos.Directory)
	if reflect.DeepEqual(previous.rows, rows) && reflect.DeepEqual(previous.repositories, repositories) {
		return
	}
	snapshot := &referenceSnapshot{rows: rows, repositories: repositories}
	scope.references.Store(snapshot)
	routes.refreshReferences(scope.ctx, snapshot)
	if !reflect.DeepEqual(previous.rows, rows) {
		routes.runtime.events.publishVolatile("reference.updated", directory, struct{}{})
	}
}

func (routes *configRoutes) refreshReferenceLocations() {
	routes.mu.Lock()
	locations := maps.Clone(routes.scopes)
	routes.mu.Unlock()
	for _, scope := range locations {
		if references := scope.references.Load(); references != nil {
			routes.refreshReferences(scope.ctx, references)
		}
	}
}

func (routes *configRoutes) refreshReferences(ctx context.Context, snapshot *referenceSnapshot) {
	for _, repo := range snapshot.repositories {
		routes.pulls.Go(func() {
			if err := routes.repos.Ensure(ctx, repo); err != nil && !errors.Is(err, context.Canceled) {
				slog.WarnContext(ctx, "materialize V2 reference repository", "error", err)
			}
		})
	}
}
