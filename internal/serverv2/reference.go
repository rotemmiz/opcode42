package serverv2

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
	"github.com/rotemmiz/opcode42/internal/session"
)

type referenceSnapshot struct {
	rows         []resource.Reference
	repositories []resource.ReferenceRepository
	guidance     []session.V2ReferenceInstruction // nil until the catalog is loaded
	pluginReady  <-chan struct{}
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
	snapshot := routes.activateReferences(r.Context(), directory, scope)
	writeJSON(w, http.StatusOK, scopedCatalog{location, snapshot.rows})
}

func (routes *configRoutes) activateReferences(ctx context.Context, directory string, scope *configLocation) *referenceSnapshot {
	if snapshot := scope.references.Load(); snapshot != nil {
		return snapshot
	}
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if snapshot := scope.references.Load(); snapshot != nil {
		return snapshot
	}
	snapshot := &referenceSnapshot{rows: []resource.Reference{}}
	if err := routes.plugins.start(directory, scope); err != nil {
		slog.WarnContext(ctx, "activate V2 reference plugins", "directory", directory, "error", err)
	}
	scope.references.Store(snapshot)
	routes.changed()
	return snapshot
}

// A model step can be the first catalog consumer. Wait outside the session
// mutation lock so plugin setup can enqueue prompts without blocking activation.
func (routes *configRoutes) promptReferenceScope(ctx context.Context, directory string) (*configLocation, error) {
	scope, err := routes.location(directory)
	if err != nil {
		return nil, err
	}
	routes.activateReferences(ctx, directory, scope)
	for {
		snapshot, ready := scope.references.Load(), routes.plugins.readiness(directory)
		if snapshot.guidance != nil && snapshot.pluginReady == ready {
			return scope, nil
		}
		if ready != nil {
			select {
			case <-ready:
			case <-scope.ctx.Done():
				return nil, scope.ctx.Err()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		scope.reload.Lock()
		err := scope.ctx.Err()
		if err == nil && scope.references.Load() == snapshot {
			routes.reloadReferences(directory, scope, *scope.entries.Load())
		}
		scope.reload.Unlock()
		if err != nil {
			return nil, err
		}
	}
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
	workers, ready, settled := routes.plugins.snapshot(directory)
	if !settled {
		return
	}
	var sources []resource.NamedReference
	for _, plugin := range workers {
		updated, err := plugin.ApplyReferences(scope.ctx, sources)
		if err != nil {
			slog.Warn("apply V2 plugin references", "directory", directory, "error", err)
			continue
		}
		sources = updated
	}
	sources = resource.ApplyConfigReferences(directory, entries, sources)
	rows, repositories := resource.ResolveReferences(sources, routes.repos.Directory)
	rowsChanged := !reflect.DeepEqual(previous.rows, rows)
	reposChanged := !reflect.DeepEqual(previous.repositories, repositories)
	if previous.guidance != nil && previous.pluginReady == ready && !rowsChanged && !reposChanged {
		return
	}
	snapshot := &referenceSnapshot{rows: rows, repositories: repositories, guidance: previous.guidance, pluginReady: ready}
	if snapshot.guidance == nil || rowsChanged {
		snapshot.guidance = referenceGuidance(rows)
	}
	scope.references.Store(snapshot)
	if reposChanged {
		routes.refreshReferences(scope.ctx, snapshot)
	}
	if rowsChanged {
		routes.runtime.events.publishVolatile("reference.updated", directory, struct{}{})
	}
}

func referenceGuidance(rows []resource.Reference) []session.V2ReferenceInstruction {
	guidance := make([]session.V2ReferenceInstruction, 0)
	for _, row := range rows {
		if row.Description != nil {
			guidance = append(guidance, session.V2ReferenceInstruction{Name: row.Name, Path: row.Path, Description: *row.Description})
		}
	}
	if len(guidance) > 1 {
		// Stock's default locale compares accents and case after the letters.
		order := collate.New(language.English)
		slices.SortStableFunc(guidance, func(a, b session.V2ReferenceInstruction) int {
			return order.CompareString(a.Name, b.Name)
		})
	}
	return guidance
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
