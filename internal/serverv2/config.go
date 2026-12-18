package serverv2

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/pty"
	"github.com/rotemmiz/opcode42/internal/resource"
)

type configRoutes struct {
	loader  config.V2Loader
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
	pending configWatchChanges
	watches map[string]int
	start   sync.Once
	watchMu sync.Mutex
	watcher *fsnotify.Watcher
	changes chan struct{}
	done    chan struct{}
}

type configLocation struct {
	webSearch    webSearchState
	reload       sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
	entries      atomic.Pointer[[]config.Entry]
	references   atomic.Pointer[referenceSnapshot]
	skills       atomic.Pointer[skillSnapshot]
	agents       atomic.Pointer[agentSnapshot]
	skillLayers  *skillLayers
	configWatch  configWatchSet
	skillWatch   configWatchSet
	guiWatch     configWatchSet
	guiRevisions map[string]string
	sourceWatch  configWatchSet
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

type configWatchChanges struct {
	inputs map[configWatchInput]fsnotify.Op
	rescan bool
}

func (changes *configWatchChanges) affects(set configWatchSet) bool {
	if changes.rescan {
		return len(set.inputs) != 0
	}
	for input := range changes.inputs {
		if _, watched := set.inputs[input]; watched {
			return true
		}
	}
	return false
}

func (routes *configRoutes) v2Loader() config.V2Loader {
	if routes == nil {
		return config.V2Loader{}
	}
	return routes.loader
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
	entries, err := routes.loader.Entries(directory)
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

func (routes *configRoutes) flags(w http.ResponseWriter, r *http.Request) {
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
	const codeMode = "full_codemode"
	flags := map[string]bool{codeMode: experimentalFlag(*scope.entries.Load(), codeMode)}
	writeJSON(w, http.StatusOK, scopedCatalog{location, flags})
}

// experimentalFlag resolves a wildcard-eligible flag on the release channel.
func experimentalFlag(entries []config.Entry, key string) bool {
	overrides := make(map[string]bool)
	for item := range strings.SplitSeq(os.Getenv("OPENCODE_FLAGS"), ",") {
		if item = strings.TrimSpace(item); item != "" {
			name, disabled := strings.CutPrefix(item, "-")
			overrides[name] = !disabled
		}
	}
	if enabled, ok := overrides[key]; ok {
		return enabled
	}
	if overrides["all"] {
		return true
	}

	// The last experimental block owns the named value. The all_flags
	// fallback can still come from a lower-priority block.
	var experimental map[string]any
	for _, entry := range slices.Backward(entries) {
		flags, _ := entry.Info["experimental"].(map[string]any)
		if flags == nil {
			continue
		}
		if experimental == nil {
			experimental = flags
			if enabled, ok := experimental[key].(bool); ok {
				return enabled
			}
		}
		if enabled, ok := flags["all_flags"].(bool); ok {
			return enabled
		}
	}
	return false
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
	routes.reload(directory, scope, nil)
	routes.changed()
	w.WriteHeader(http.StatusNoContent)
}

func (routes *configRoutes) reload(directory string, scope *configLocation, changes *configWatchChanges) {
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
	entries, err := routes.loader.Entries(directory)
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
	if changes != nil {
		if changes.affects(scope.sourceWatch) {
			routes.trackPluginSources(directory, scope)
		}
		if routes.trackPluginGUI(directory, scope) {
			routes.runtime.events.publishVolatile("plugin.updated", directory, struct{}{})
		}
		routes.reloadSkills(directory, scope, entries)
		routes.reloadReferences(directory, scope, entries)
		if err := routes.publishAgentSnapshot(directory, scope, config.EntryDocuments(entries), false); err != nil {
			slog.Warn("apply V2 plugin agents", "error", err)
		}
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
	routes.releaseWatches(scope.guiWatch)
	routes.releaseWatches(scope.sourceWatch)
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

func (routes *configRoutes) trackPluginSources(directory string, scope *configLocation) {
	if routes.watcher == nil {
		return
	}
	host := routes.plugins.host
	paths, settled := host.LocalSourcePaths(directory)
	if !settled {
		return
	}
	var watches configWatchSet
	track := func(path string, children bool) {
		routes.trackPath(path, children, &watches)
		dir := path
		if !children {
			dir = filepath.Dir(path)
		}
		// Watch the directory as an entry of its parent, too. A deployment
		// can replace the whole plugin directory without touching any file.
		routes.trackPath(dir, false, &watches)
	}
	for path, children := range paths {
		track(path, children)
		if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
			track(resolved, children)
		}
	}
	routes.releaseWatches(scope.sourceWatch)
	scope.sourceWatch = watches
	// A save between module discovery and watch installation still needs a reload.
	host.RefreshLocalSources(directory)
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
			for _, input := range []configWatchInput{
				{path: event.Name},
				{path: filepath.Dir(event.Name), children: true},
			} {
				if routes.inputs[input] > 0 {
					if routes.pending.inputs == nil {
						routes.pending.inputs = make(map[configWatchInput]fsnotify.Op)
					}
					routes.pending.inputs[input] |= event.Op
					routes.changed()
				}
			}
			routes.mu.Unlock()
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			slog.Warn("watch V2 configuration files", "error", err)
			routes.mu.Lock()
			routes.pending.rescan = true
			routes.mu.Unlock()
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
			changes := routes.pending
			routes.pending = configWatchChanges{}
			routes.mu.Unlock()
			routes.rearmWatches(changes)
			var workers sync.WaitGroup
			for directory, scope := range scopes {
				workers.Go(func() { routes.reload(directory, scope, &changes) })
			}
			workers.Wait()
		}
	}
}

func (routes *configRoutes) rearmWatches(changes configWatchChanges) {
	routes.watchMu.Lock()
	defer routes.watchMu.Unlock()
	for input, operation := range changes.inputs {
		if !input.children && operation&(fsnotify.Remove|fsnotify.Rename) != 0 && routes.watches[input.path] > 0 {
			// A directory replaced at the same path can still have a watch
			// on its old inode. Remove it before watching the new directory.
			_ = routes.watcher.Remove(input.path)
			_ = routes.watcher.Add(input.path)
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
