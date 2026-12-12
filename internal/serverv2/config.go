package serverv2

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/pty"
)

type configRoutes struct {
	cwd     string
	runtime *nativeMCP

	writer  sync.Mutex
	mu      sync.Mutex
	scopes  map[string]*configLocation
	inputs  map[string]struct{}
	start   sync.Once
	watchMu sync.Mutex
	watcher *fsnotify.Watcher
	changes chan struct{}
	done    chan struct{}
}

type configLocation struct {
	reload  sync.Mutex
	entries atomic.Pointer[[]config.Entry]
}

func newConfigRoutes(cwd string, runtime *nativeMCP) *configRoutes {
	return &configRoutes{
		cwd: cwd, runtime: runtime, scopes: make(map[string]*configLocation),
		inputs: make(map[string]struct{}), changes: make(chan struct{}, 1), done: make(chan struct{}),
	}
}

func (routes *configRoutes) location(directory string) (*configLocation, error) {
	if err := routes.runtime.ctx.Err(); err != nil {
		return nil, err
	}
	routes.start.Do(routes.startWatch)
	routes.mu.Lock()
	scope := routes.scopes[directory]
	if scope == nil {
		scope = &configLocation{}
		routes.scopes[directory] = scope
	}
	routes.mu.Unlock()
	if scope.entries.Load() != nil {
		return scope, nil
	}
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if scope.entries.Load() != nil {
		return scope, nil
	}
	routes.track(directory)
	entries, err := config.LoadEntries(directory)
	if err != nil {
		return nil, err
	}
	scope.entries.Store(&entries)
	return scope, nil
}

func (routes *configRoutes) get(w http.ResponseWriter, r *http.Request) {
	_, directory, ok := catalogLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	scope, err := routes.location(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wireConfigEntries(*scope.entries.Load()))
}

func (routes *configRoutes) shells(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := catalogLocation(w, r, routes.cwd); ok {
		writeJSON(w, http.StatusOK, pty.NativeShells())
	}
}

func (routes *configRoutes) patch(w http.ResponseWriter, r *http.Request) {
	_, directory, ok := catalogLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	body, ok := readV2Payload(w, r, "configPatch")
	if !ok {
		return
	}
	scope, err := routes.location(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	routes.writer.Lock()
	err = config.PatchGlobal(body)
	routes.writer.Unlock()
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	routes.reload(directory, scope)
	routes.changed()
	w.WriteHeader(http.StatusNoContent)
}

func (routes *configRoutes) reload(directory string, scope *configLocation) {
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if routes.runtime.ctx.Err() != nil {
		return
	}
	previous := scope.entries.Load()
	if previous == nil {
		return
	}
	routes.track(directory)
	entries, err := config.LoadEntries(directory)
	if err != nil {
		slog.Error("reload V2 configuration", "directory", directory, "error", err)
		return
	}
	if reflect.DeepEqual(*previous, entries) {
		return
	}
	scope.entries.Store(&entries)
	if !reflect.DeepEqual(wireConfigEntries(*previous), wireConfigEntries(entries)) {
		routes.runtime.events.publishVolatile("config.updated", directory, map[string]any{})
	}
	if err := routes.runtime.refresh(directory, config.EntryDocuments(entries)); err != nil {
		slog.Error("reload V2 MCP", "directory", directory, "error", err)
	}
}

func (routes *configRoutes) track(directory string) {
	if routes.watcher == nil {
		return
	}
	for _, path := range config.InputFiles(directory) {
		path, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		routes.trackPath(path)
		if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
			routes.trackPath(resolved)
		}
	}
}

func (routes *configRoutes) trackPath(path string) {
	routes.watchMu.Lock()
	defer routes.watchMu.Unlock()
	for routes.runtime.ctx.Err() == nil {
		routes.mu.Lock()
		routes.inputs[path] = struct{}{}
		routes.mu.Unlock()
		dir := filepath.Dir(path)
		if dir == path || filepath.Dir(dir) == dir {
			return
		}
		if err := routes.watcher.Add(dir); err == nil {
			return
		}
		path = dir
	}
}

func (routes *configRoutes) changed() {
	select {
	case routes.changes <- struct{}{}:
	default:
	}
}

func (routes *configRoutes) startWatch() {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		slog.Warn("cannot watch V2 configuration files", "error", err)
	}
	routes.watcher = watcher
	if watcher != nil {
		go routes.receive(watcher)
	}
	go routes.watch()
}

// Drain fsnotify channels independently of reloading. Some kernels require
// the event consumer to keep draining while another goroutine registers a path.
func (routes *configRoutes) receive(watcher *fsnotify.Watcher) {
	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			routes.mu.Lock()
			_, input := routes.inputs[event.Name]
			routes.mu.Unlock()
			if input {
				routes.changed()
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			slog.Warn("watch V2 configuration files", "error", err)
			routes.changed()
		}
	}
}

func (routes *configRoutes) watch() {
	defer close(routes.done)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		select {
		case <-routes.runtime.ctx.Done():
			if routes.watcher != nil {
				routes.watchMu.Lock()
				_ = routes.watcher.Close()
				routes.watchMu.Unlock()
			}
			return
		case <-routes.changes:
			timer.Reset(100 * time.Millisecond)
		case <-timer.C:
			routes.mu.Lock()
			scopes := maps.Clone(routes.scopes)
			routes.mu.Unlock()
			var workers sync.WaitGroup
			for directory, scope := range scopes {
				workers.Go(func() { routes.reload(directory, scope) })
			}
			workers.Wait()
		}
	}
}

func (routes *configRoutes) wait(ctx context.Context) error {
	routes.start.Do(func() { close(routes.done) })
	select {
	case <-routes.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func configTitle(document map[string]any) map[string]any {
	agents, _ := document["agents"].(map[string]any)
	title, _ := agents["title"].(map[string]any)
	return title
}
