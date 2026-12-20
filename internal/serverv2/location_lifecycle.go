package serverv2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Directory keys are lexical. Two paths may share a checkout and still have
// independent live services and pending decisions.
type locationLifecycle struct {
	cwd         string
	config      *configRoutes
	mcp         *nativeMCP
	plugins     *pluginRoutes
	terminals   *ptyRoutes
	forms       *v2Forms
	permissions *permissionRuntime
	signIns     *integrationAttempts
	prompts     *promptRuntime

	mutation sync.Mutex
	mu       sync.Mutex
	loaded   map[string]*liveLocation
	order    []string
}

type liveLocation struct {
	sync.RWMutex
	projectMu sync.Mutex
	project   atomic.Pointer[locationProject]
}

type locationRequestKey struct{}

type locationRequest struct {
	lifecycle *locationLifecycle
	release   func()
	scope     *liveLocation
}

func (locations *locationLifecycle) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := &locationRequest{lifecycle: locations}
		ctx := context.WithValue(r.Context(), locationRequestKey{}, request)
		defer releaseLocation(ctx)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func releaseLocation(ctx context.Context) {
	if request, ok := ctx.Value(locationRequestKey{}).(*locationRequest); ok && request.release != nil {
		request.release()
		request.release = nil
		request.scope = nil
	}
}

func holdLocation(ctx context.Context, directory string) {
	if request, ok := ctx.Value(locationRequestKey{}).(*locationRequest); ok && request.release == nil {
		request.scope = request.lifecycle.acquireScope(directory)
		request.release = request.scope.RUnlock
	}
}

func (locations *locationLifecycle) acquire(directory string) func() {
	return locations.acquireScope(directory).RUnlock
}

func (locations *locationLifecycle) acquireScope(directory string) *liveLocation {
	for {
		gate := locations.ensureLocationGate(directory)
		gate.RLock()
		locations.mu.Lock()
		current := locations.loaded[directory] == gate
		locations.mu.Unlock()
		if current {
			return gate
		}
		gate.RUnlock()
	}
}

func (locations *locationLifecycle) ensureLocationGate(directory string) *liveLocation {
	locations.mu.Lock()
	defer locations.mu.Unlock()
	gate := locations.loaded[directory]
	if gate == nil {
		gate = &liveLocation{}
		locations.loaded[directory] = gate
		locations.order = append(locations.order, directory)
	}
	return gate
}

func resolveLiveLocationProject(ctx context.Context, directory string) locationProject {
	request, _ := ctx.Value(locationRequestKey{}).(*locationRequest)
	if request == nil || request.scope == nil {
		return resolveLocationProject(ctx, directory)
	}
	scope := request.scope
	if project := scope.project.Load(); project != nil {
		return *project
	}
	// Only the first request for this live location needs to run Git.
	scope.projectMu.Lock()
	defer scope.projectMu.Unlock()
	if project := scope.project.Load(); project != nil {
		return *project
	}
	project := resolveLocationProject(ctx, directory)
	if ctx.Err() == nil {
		scope.project.Store(&project)
	}
	return project
}

func cachedLiveLocationProject(ctx context.Context, directory string) *locationProject {
	request, _ := ctx.Value(locationRequestKey{}).(*locationRequest)
	if request == nil {
		return nil
	}
	locations := request.lifecycle
	locations.mu.Lock()
	scope := locations.loaded[directory]
	locations.mu.Unlock()
	if scope == nil {
		return nil
	}
	return scope.project.Load()
}

func (locations *locationLifecycle) list(w http.ResponseWriter, _ *http.Request) {
	locations.mu.Lock()
	items := make([]sessionLocation, 0, len(locations.order))
	for _, directory := range locations.order {
		items = append(items, sessionLocation{Directory: directory})
	}
	locations.mu.Unlock()
	writeJSON(w, http.StatusOK, items)
}

func (locations *locationLifecycle) evict(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	directory := normalizeRequestedDirectory(requestDirectory(r, locations.cwd))
	locations.mutation.Lock()
	defer locations.mutation.Unlock()
	locations.mu.Lock()
	gate := locations.loaded[directory]
	locations.mu.Unlock()
	if gate != nil {
		gate.Lock()
		defer gate.Unlock()
		locations.invalidate(directory)
	}
	w.WriteHeader(http.StatusNoContent)
}

// invalidate drops a scope while its location gate is held exclusively.
func (locations *locationLifecycle) invalidate(directory string) {
	if _, err := locations.dispose(directory); err != nil {
		slog.Error("evict V2 location", "directory", directory, "error", err)
	}
	locations.mcp.events.publishVolatile("location.shutdown", directory, struct{}{})
	locations.forget(directory)
}

func (locations *locationLifecycle) forget(directory string) {
	locations.mu.Lock()
	defer locations.mu.Unlock()
	delete(locations.loaded, directory)
	locations.order = slices.DeleteFunc(locations.order, func(key string) bool { return key == directory })
}

func (locations *locationLifecycle) reload(w http.ResponseWriter, _ *http.Request) {
	locations.mutation.Lock()
	defer locations.mutation.Unlock()
	locations.mu.Lock()
	directories := slices.Clone(locations.order)
	gates := make([]*liveLocation, 0, len(directories))
	for _, directory := range directories {
		gates = append(gates, locations.loaded[directory])
	}
	locations.mu.Unlock()
	for _, gate := range gates {
		gate.Lock()
		defer gate.Unlock()
	}
	previous := make([]disposedServices, len(directories))
	var failure error
	for i, directory := range directories {
		var err error
		previous[i], err = locations.dispose(directory)
		gates[i].project.Store(nil)
		failure = errors.Join(failure, err)
		locations.mcp.events.publishVolatile("location.shutdown", directory, struct{}{})
	}
	var rebuilding sync.WaitGroup
	results := make([]error, len(directories))
	for i, directory := range directories {
		rebuilding.Go(func() {
			err := locations.rebuild(directory, previous[i])
			if err != nil {
				// A failed build can have opened configuration watches or an
				// MCP scope before another service failed.
				_, cleanupErr := locations.dispose(directory)
				err = errors.Join(err, cleanupErr)
				locations.forget(directory)
			}
			results[i] = err
		})
	}
	rebuilding.Wait()
	failure = errors.Join(failure, errors.Join(results...))
	if failure != nil {
		slog.Error("reload V2 locations", "error", failure)
		writeJSON(w, http.StatusServiceUnavailable, struct {
			apiError
			Service string `json:"service"`
		}{apiError{"ServiceUnavailableError", failure.Error()}, "location"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type disposedServices struct {
	config bool
	mcp    bool
	plugin bool
}

func (locations *locationLifecycle) dispose(directory string) (disposedServices, error) {
	locations.signIns.evict(directory)
	if locations.plugins.browser != nil {
		locations.plugins.browser.revokeLocation(directory)
	}
	locations.prompts.closeLocationModelSockets(directory)
	unlock := locations.permissions.writer.lockMutations()
	mcp := locations.mcp.detach(directory)
	locations.forms.evict(directory)
	locations.permissions.evict(directory)
	unlock()
	if mcp != nil {
		mcp.close()
	}
	config := locations.config.evict(directory)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(locations.mcp.ctx), 5*time.Second)
	defer cancel()
	err := locations.terminals.evict(ctx, directory)
	var plugin bool
	if host := locations.plugins.host; host != nil {
		var pluginErr error
		plugin, pluginErr = host.Evict(ctx, directory)
		err = errors.Join(err, pluginErr)
	}
	return disposedServices{config, mcp != nil, plugin}, err
}

func (locations *locationLifecycle) rebuild(directory string, previous disposedServices) error {
	info, err := os.Stat(resolveLocationPath(locations.cwd, directory))
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return fmt.Errorf("directory not found: %s", directory)
	}
	if err != nil {
		return err
	}
	if previous.mcp {
		_, err = locations.mcp.manager(locations.mcp.ctx, directory)
	} else if previous.config {
		_, err = locations.config.location(directory)
	}
	if previous.plugin {
		_, pluginErr := locations.plugins.load(locations.mcp.ctx, directory)
		err = errors.Join(err, pluginErr)
	}
	return err
}
