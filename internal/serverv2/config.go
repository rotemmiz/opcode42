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
	"github.com/rotemmiz/opcode42/internal/resource"
)

type configRoutes struct {
	cwd     string
	version string
	runtime *nativeMCP
	plugins *pluginRoutes
	puller  *resource.V2SkillPuller
	repos   *resource.ReferenceCache
	pulls   sync.WaitGroup

	writer  sync.Mutex
	mu      sync.Mutex
	scopes  map[string]*configLocation
	inputs  map[configWatchInput]int
	watches map[string]int
	start   sync.Once
	watchMu sync.Mutex
	watcher *fsnotify.Watcher
	changes chan struct{}
	done    chan struct{}
}

type configLocation struct {
	reload       sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
	entries      atomic.Pointer[[]config.Entry]
	references   atomic.Pointer[referenceSnapshot]
	skills       atomic.Pointer[skillSnapshot]
	skillLayers  *skillLayers
	configWatch  configWatchSet
	skillWatch   configWatchSet
	skillSources []resource.V2SkillSource
	remoteSkills map[string]*remoteSkillLocation
}

func (scope *configLocation) pluginEntries() []config.Entry {
	return *scope.entries.Load()
}

type configWatchSet struct {
	inputs  map[configWatchInput]struct{}
	watches map[string]struct{}
}

type configWatchInput struct {
	path     string
	children bool
}

func newConfigRoutes(cwd, version string, runtime *nativeMCP) *configRoutes {
	return &configRoutes{
		cwd: cwd, version: version, runtime: runtime, scopes: make(map[string]*configLocation),
		puller: resource.NewV2SkillPuller(runtime.ctx),
		repos:  resource.NewReferenceCache(runtime.ctx),
		inputs: make(map[configWatchInput]int), watches: make(map[string]int), changes: make(chan struct{}, 1), done: make(chan struct{}),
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
		ctx, cancel := context.WithCancel(routes.runtime.ctx)
		scope = &configLocation{ctx: ctx, cancel: cancel}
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
	routes.track(directory, scope)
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
	routes.reload(directory, scope, false)
	routes.changed()
	w.WriteHeader(http.StatusNoContent)
}

func (routes *configRoutes) reload(directory string, scope *configLocation, refreshSkills bool) {
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if scope.ctx.Err() != nil {
		return
	}
	previous := scope.entries.Load()
	if previous == nil {
		return
	}
	routes.track(directory, scope)
	entries, err := config.LoadEntries(directory)
	if err != nil {
		slog.Error("reload V2 configuration", "directory", directory, "error", err)
		entries = *previous
	}
	if !reflect.DeepEqual(*previous, entries) {
		scope.entries.Store(&entries)
		if plugins := routes.plugins; plugins != nil && plugins.host != nil {
			plugins.host.Refresh(directory, entries)
		}
		maps.DeleteFunc(scope.remoteSkills, func(_ string, remote *remoteSkillLocation) bool {
			return remote.loaded && len(remote.roots) == 0
		})
		if !reflect.DeepEqual(wireConfigEntries(*previous), wireConfigEntries(entries)) {
			routes.runtime.events.publishVolatile("config.updated", directory, map[string]any{})
		}
		if err := routes.runtime.refresh(directory, config.EntryDocuments(entries)); err != nil {
			slog.Error("reload V2 MCP", "directory", directory, "error", err)
		}
	}
	if refreshSkills {
		routes.reloadSkills(directory, scope, entries)
		routes.reloadReferences(directory, scope, entries)
	}
}

func (routes *configRoutes) evict(directory string) bool {
	routes.mu.Lock()
	scope := routes.scopes[directory]
	delete(routes.scopes, directory)
	routes.mu.Unlock()
	if scope == nil {
		return false
	}
	scope.cancel()
	scope.reload.Lock()
	defer scope.reload.Unlock()
	routes.releaseWatches(scope.configWatch)
	routes.releaseWatches(scope.skillWatch)
	return true
}

func (routes *configRoutes) releaseWatches(set configWatchSet) {
	routes.watchMu.Lock()
	defer routes.watchMu.Unlock()
	routes.mu.Lock()
	for path := range set.inputs {
		routes.inputs[path]--
		if routes.inputs[path] == 0 {
			delete(routes.inputs, path)
		}
	}
	routes.mu.Unlock()
	for dir := range set.watches {
		routes.watches[dir]--
		if routes.watches[dir] == 0 {
			delete(routes.watches, dir)
			_ = routes.watcher.Remove(dir)
		}
	}
}

func (routes *configRoutes) track(directory string, scope *configLocation) {
	if routes.watcher == nil {
		return
	}
	for _, path := range config.InputFiles(directory) {
		path, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		routes.trackPath(path, false, &scope.configWatch)
		if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
			routes.trackPath(resolved, false, &scope.configWatch)
		}
	}
}

func (routes *configRoutes) trackPath(path string, children bool, set *configWatchSet) {
	routes.watchMu.Lock()
	defer routes.watchMu.Unlock()
	if set.inputs == nil {
		set.inputs = make(map[configWatchInput]struct{})
		set.watches = make(map[string]struct{})
	}
	addInput := func(input configWatchInput) {
		if _, ok := set.inputs[input]; !ok {
			set.inputs[input] = struct{}{}
			routes.mu.Lock()
			routes.inputs[input]++
			routes.mu.Unlock()
		}
	}
	dir := filepath.Dir(path)
	addInput(configWatchInput{path: path})
	if children {
		addInput(configWatchInput{path: path, children: true})
		dir = path
	}
	for routes.runtime.ctx.Err() == nil && filepath.Dir(dir) != dir {
		if err := routes.watcher.Add(dir); err == nil {
			if _, ok := set.watches[dir]; !ok {
				set.watches[dir] = struct{}{}
				routes.watches[dir]++
			}
			return
		}
		addInput(configWatchInput{path: dir})
		dir = filepath.Dir(dir)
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
			input := routes.inputs[configWatchInput{path: event.Name}] > 0 ||
				routes.inputs[configWatchInput{path: filepath.Dir(event.Name), children: true}] > 0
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
	defer func() {
		routes.pulls.Wait()
		close(routes.done)
	}()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	references := time.NewTicker(time.Hour)
	defer references.Stop()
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
		case <-references.C:
			routes.refreshReferenceLocations()
		case <-timer.C:
			routes.mu.Lock()
			scopes := maps.Clone(routes.scopes)
			routes.mu.Unlock()
			var workers sync.WaitGroup
			for directory, scope := range scopes {
				workers.Go(func() { routes.reload(directory, scope, true) })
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
