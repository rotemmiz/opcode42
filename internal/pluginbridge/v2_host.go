package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
	"github.com/rotemmiz/opcode42/internal/storage"
)

const readyTimeout = 30 * time.Second

// V2PluginPrompt admits a plugin prompt in the location of its owning worker.
type V2PluginPrompt func(context.Context, string, json.RawMessage, json.RawMessage) (any, error)

// V2PluginCallbacks binds a worker to the services in its owning location.
type V2PluginCallbacks struct {
	Prompt             V2PluginPrompt
	Session            func(context.Context, string, json.RawMessage) (any, error)
	AssertPermission   func(context.Context, json.RawMessage) (any, error)
	LocationInfo       func(context.Context) any
	EmitRPC            func(string, json.RawMessage)
	SubscribeEvents    func([]string) (V2PluginEvents, error)
	Ready              func()
	IntegrationChanged func()
	ArtifactChanged    func()
	WebSearchChanged   func()
	ReadSkills         func() (any, error)
	SkillsChanged      func()
	AgentsChanged      func() error
	ReadReferences     func() any
	ReferencesChanged  func()
}

// V2Host owns the lazily started native plugin workers.
type V2Host struct {
	db             *storage.DB
	runtime        string
	script         string
	ctx            context.Context
	cancel         context.CancelFunc
	mu             sync.Mutex
	scopes         map[string]*v2PluginScope
	evicting       int // Removed scopes whose disposers are still running.
	packages       map[string]*v2PackageState
	closed         bool
	shared         bool
	browser        V2BrowserCallback
	browserProcess *v2PluginProcess
}

type v2PluginScope struct {
	ctx    context.Context
	cancel context.CancelFunc
	hooks  V2PluginCallbacks
	// The host mutex protects the desired configuration, active workers, and
	// readiness of this location. One goroutine applies changes in order.
	specs         []v2PluginSpec
	plugins       []*V2Plugin
	localFailures map[string]*V2Plugin
	ready         chan struct{}
	process       *v2PluginProcess
	activated     bool
}

// V2Plugin exposes the registered contributions of one scoped worker.
type V2Plugin struct {
	spec           v2PluginSpec
	id             string
	source         map[string]string
	localSources   []v2PluginSource
	localModule    uint64
	guiPath        string
	guiOnly        bool
	unresolved     bool
	tui            bool
	rpc            bool
	server         bool
	problem        string
	registrations  atomic.Pointer[v2PluginRegistrations]
	suspension     atomic.Pointer[v2PluginPolicy]
	skills         atomic.Bool
	agents         atomic.Bool
	permissionHook atomic.Uint64
	integrations   atomic.Bool
	artifacts      atomic.Bool
	webSearch      atomic.Bool
	v2Worker
}

// NewV2Host creates the supervisor without starting Bun or reading plugin configuration.
func NewV2Host(db *storage.DB, runtime, script string) *V2Host {
	ctx, cancel := context.WithCancel(context.Background())
	return &V2Host{db: db, runtime: runtime, script: script, ctx: ctx, cancel: cancel,
		shared: os.Getenv("OPCODE42_V2_SHARED_PLUGIN_HOST") == "1",
		scopes: make(map[string]*v2PluginScope), packages: make(map[string]*v2PackageState)}
}

// Catalog reports registrations for an activated location without activating it.
func (host *V2Host) Catalog(directory string) []any {
	workers, _, _, failures := host.snapshot(directory)
	result := []any{}
	var unresolved []any
	for _, worker := range workers {
		if worker.unresolved {
			continue
		}
		if failed := failures[worker.spec.target]; failed != nil {
			if failed.id != "" {
				result = append(result, host.catalogRow(failed))
				continue
			}
			row := host.catalogRow(failed)
			row["features"] = map[string]bool{"server": true}
			unresolved = append(unresolved, row)
		}
		result = append(result, host.catalogRow(worker))
	}
	return append(result, unresolved...)
}

func (host *V2Host) catalogRow(worker *V2Plugin) map[string]any {
	state := map[string]string{"status": "active"}
	features := map[string]bool{}
	if worker.server {
		features["server"] = true
	}
	if worker.guiPath != "" {
		features["gui"] = true
	}
	if worker.tui {
		features["tui"] = true
	}
	if worker.rpc {
		features["rpc"] = true
	}
	if !worker.running() && !worker.guiOnly {
		problem := worker.problem
		if problem == "" {
			problem = "Plugin worker exited"
			features = map[string]bool{}
		}
		state = map[string]string{"status": "failed", "error": problem}
	}
	row := map[string]any{"source": host.packageSource(worker), "features": features, "state": state}
	if worker.id != "" {
		row["id"] = worker.id
	}
	return row
}

// Current returns the contributions that have finished activating.
func (host *V2Host) Current(directory string) []*V2Plugin {
	workers, _, _ := host.Snapshot(directory)
	return workers
}

// Snapshot pairs visible contributions with their activation state.
func (host *V2Host) Snapshot(directory string) ([]*V2Plugin, <-chan struct{}, bool) {
	workers, ready, settled, _ := host.snapshot(directory)
	return workers, ready, settled
}

func (host *V2Host) snapshot(directory string) ([]*V2Plugin, <-chan struct{}, bool, map[string]*V2Plugin) {
	host.mu.Lock()
	defer host.mu.Unlock()
	scope := host.scopes[directory]
	if scope == nil {
		return nil, nil, true, nil
	}
	if pluginPending(scope.ready) {
		var retained []*V2Plugin
		for _, worker := range scope.plugins {
			if slices.ContainsFunc(scope.specs, worker.retainedBy) {
				retained = append(retained, worker)
			}
		}
		return retained, scope.ready, false, nil
	}
	return scope.plugins, scope.ready, true, scope.localFailures
}

// Readiness identifies the most recent configuration change. A nil or closed
// channel means the location has settled.
func (host *V2Host) Readiness(directory string) <-chan struct{} {
	host.mu.Lock()
	defer host.mu.Unlock()
	if scope := host.scopes[directory]; scope != nil {
		return scope.ready
	}
	return nil
}

// Start requests activation without waiting for setup. Entries reads the
// caller's current config snapshot and must not block or call back into the host.
func (host *V2Host) Start(directory string, entries func() []config.Entry, callbacks V2PluginCallbacks) error {
	_, err := host.startScope(directory, entries, callbacks)
	return err
}

// Load waits for activation before dispatching a command in the location.
func (host *V2Host) Load(ctx context.Context, directory string, entries func() []config.Entry, callbacks V2PluginCallbacks) ([]*V2Plugin, error) {
	scope, err := host.startScope(directory, entries, callbacks)
	if err != nil {
		return nil, err
	}
	for {
		host.mu.Lock()
		ready, workers := scope.ready, scope.plugins
		pending := pluginPending(ready)
		evicted := host.scopes[directory] != scope
		host.mu.Unlock()
		if evicted {
			return nil, context.Canceled
		}
		if !pending {
			return workers, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ready:
		}
	}
}

func (host *V2Host) startScope(directory string, entries func() []config.Entry, callbacks V2PluginCallbacks) (*v2PluginScope, error) {
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.closed {
		return nil, context.Canceled
	}
	scope := host.scopes[directory]
	if scope == nil {
		ctx, cancel := context.WithCancel(host.ctx)
		scope = &v2PluginScope{ctx: ctx, cancel: cancel, hooks: callbacks}
		host.scopes[directory] = scope
		host.updateScope(directory, scope, host.pluginSpecs(entries(), directory))
	}
	return scope, nil
}

// Refresh reconciles an already requested location with its watched configuration.
func (host *V2Host) Refresh(directory string, entries []config.Entry) {
	host.mu.Lock()
	defer host.mu.Unlock()
	if scope := host.scopes[directory]; scope != nil && !host.closed {
		host.updateScope(directory, scope, host.pluginSpecs(entries, directory))
	}
}

func (host *V2Host) updateScope(directory string, scope *v2PluginScope, specs []v2PluginSpec) {
	specs = slices.Clone(specs)
	for i, spec := range specs {
		if spec.local {
			if previous := slices.IndexFunc(scope.specs, func(prior v2PluginSpec) bool {
				return prior.local && prior.target == spec.target
			}); previous >= 0 {
				specs[i].sourceRevision = scope.specs[previous].sourceRevision
			}
		} else if state := host.packages[spec.target]; state != nil {
			specs[i].version = state.version
		}
	}
	if slices.Equal(scope.specs, specs) {
		return
	}
	scope.specs = specs
	host.queueActivation(directory, scope)
}

// queueActivation reuses the location's serialized configuration lifecycle.
// The caller holds host.mu.
func (host *V2Host) queueActivation(directory string, scope *v2PluginScope) {
	if !pluginPending(scope.ready) {
		scope.ready = make(chan struct{})
		go host.activate(directory, scope)
	}
}

func pluginPending(ready <-chan struct{}) bool {
	if ready == nil {
		return false
	}
	select {
	case <-ready:
		return false
	default:
		return true
	}
}

type v2PluginSpec struct {
	local   bool
	browser bool
	target  string
	options string
	version string

	sourceRevision uint64
}

func (plugin *V2Plugin) configuredBy(spec v2PluginSpec) bool {
	return plugin.retainedBy(spec) && plugin.spec.options == spec.options && plugin.spec.sourceRevision == spec.sourceRevision
}

func (plugin *V2Plugin) retainedBy(spec v2PluginSpec) bool {
	return plugin.spec.browser == spec.browser && plugin.spec.local == spec.local && plugin.spec.target == spec.target &&
		(plugin.spec.options == spec.options || spec.local && !spec.browser)
}

func (host *V2Host) pluginSpecs(entries []config.Entry, directory string) []v2PluginSpec {
	var specs []v2PluginSpec
	indices := map[string]int{}
	for _, entry := range entries {
		items, _ := entry.Info["plugins"].([]any)
		for _, item := range items {
			target, _ := item.(string)
			if target == "-"+browserPluginID {
				continue
			}
			var options map[string]any
			if object, ok := item.(map[string]any); ok {
				target, _ = object["package"].(string)
				options, _ = object["options"].(map[string]any)
			}
			if target == "" {
				continue
			}
			if ref, err := url.Parse(target); err == nil && ref.Scheme == "file" && ref.Host == "" {
				target = ref.Path
			}
			local := filepath.IsAbs(target) || strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../")
			if local && !filepath.IsAbs(target) {
				base := directory
				if entry.Path != "" {
					base = filepath.Dir(entry.Path)
				}
				target = filepath.Join(base, target)
			}
			value := "{}"
			if len(options) > 0 {
				encoded, _ := json.Marshal(options)
				value = string(encoded)
			}
			spec := v2PluginSpec{local: local, target: target, options: value}
			if index, exists := indices[target]; exists {
				specs[index] = spec
			} else {
				indices[target] = len(specs)
				specs = append(specs, spec)
			}
		}
	}
	if host.browser != nil && !config.ExcludesBuiltinPlugin(entries, browserPluginID) {
		specs = append(specs, v2PluginSpec{local: true, browser: true, target: browserPluginID, options: "{}"})
	}
	return specs
}

func (host *V2Host) activate(directory string, scope *v2PluginScope) {
	var replacedIntegrations bool
	var replacedArtifacts, replacedWebSearch bool
	for {
		host.mu.Lock()
		if host.scopes[directory] != scope {
			close(scope.ready)
			host.mu.Unlock()
			return
		}
		specs, workers := scope.specs, scope.plugins
		var retained, retired []*V2Plugin
		for _, worker := range workers {
			configured := slices.ContainsFunc(specs, worker.configuredBy)
			if slices.ContainsFunc(specs, worker.retainedBy) {
				retained = append(retained, worker)
			} else {
				retired = append(retired, worker)
			}
			if !configured || worker.shared != nil && !worker.spec.browser && !worker.running() {
				replacedIntegrations = replacedIntegrations || worker.integrations.Load()
				replacedArtifacts = replacedArtifacts || worker.artifacts.Load()
				replacedWebSearch = replacedWebSearch || worker.webSearch.Load()
			}
		}
		scope.plugins = retained
		host.mu.Unlock()

		ctx, cancel := context.WithTimeout(scope.ctx, readyTimeout)
		stopV2Plugins(ctx, retired)
		cancel()

		host.mu.Lock()
		current := host.scopes[directory] == scope && slices.Equal(scope.specs, specs)
		host.mu.Unlock()
		if !current {
			continue
		}
		workers, replaced, failures := host.activatePlugins(directory, scope, specs, retained)
		replacedIntegrations = replacedIntegrations || slices.ContainsFunc(replaced, (*V2Plugin).EditsIntegrations)
		replacedArtifacts = replacedArtifacts || slices.ContainsFunc(replaced, (*V2Plugin).EditsArtifacts)
		replacedWebSearch = replacedWebSearch || slices.ContainsFunc(replaced, (*V2Plugin).EditsWebSearch)

		host.mu.Lock()
		scope.plugins, scope.localFailures = workers, failures
		host.mu.Unlock()
		ctx, cancel = context.WithTimeout(scope.ctx, readyTimeout)
		stopV2Plugins(ctx, replaced)
		if process := scope.process; process != nil && !slices.ContainsFunc(workers, func(plugin *V2Plugin) bool {
			return plugin.process == process.worker.process && plugin.running()
		}) {
			process.close(ctx)
			scope.process = nil
		}
		cancel()

		host.mu.Lock()
		evicted := host.scopes[directory] != scope
		settled := evicted || slices.Equal(scope.specs, specs)
		var idleBrowser *v2PluginProcess
		if settled {
			close(scope.ready)
			idleBrowser = host.takeIdleBrowser()
		}
		host.mu.Unlock()
		if idleBrowser != nil {
			ctx, cancel := context.WithTimeout(host.ctx, shutdownGrace)
			idleBrowser.close(ctx)
			cancel()
		}
		if settled {
			if !evicted {
				if scope.hooks.Ready != nil {
					scope.hooks.Ready()
				}
				if scope.hooks.IntegrationChanged != nil &&
					(replacedIntegrations || slices.ContainsFunc(workers, (*V2Plugin).EditsIntegrations)) {
					scope.hooks.IntegrationChanged()
				}
				if scope.hooks.ArtifactChanged != nil &&
					(replacedArtifacts || slices.ContainsFunc(workers, (*V2Plugin).EditsArtifacts)) {
					scope.hooks.ArtifactChanged()
				}
				if scope.hooks.WebSearchChanged != nil &&
					(replacedWebSearch || slices.ContainsFunc(workers, (*V2Plugin).EditsWebSearch)) {
					scope.hooks.WebSearchChanged()
				}
			}
			return
		}
	}
}

func (host *V2Host) activatePlugins(directory string, scope *v2PluginScope, specs []v2PluginSpec, retained []*V2Plugin) ([]*V2Plugin, []*V2Plugin, map[string]*V2Plugin) {
	ctx := scope.ctx
	// Only the initial group can start a shared workspace worker. Replacements
	// can reuse it with the SDK's local loader or immutable package generations.
	useShared := false
	if host.shared && !scope.activated {
		ordinary := 0
		for _, spec := range specs {
			if !spec.browser {
				ordinary++
			}
		}
		useShared = ordinary > 1
	}
	scope.activated = true
	workers := make([]*V2Plugin, 0, len(specs))
	var replaced []*V2Plugin
	var failures map[string]*V2Plugin
	for _, spec := range specs {
		var previous *V2Plugin
		for _, worker := range retained {
			if worker.retainedBy(spec) {
				previous = worker
				break
			}
		}
		failed := scope.localFailures[spec.target]
		if previous != nil && failed != nil && failed.spec == spec &&
			(previous.running() || previous.guiOnly || previous.suspension.Load() != nil) {
			if failures == nil {
				failures = make(map[string]*V2Plugin)
			}
			failures[spec.target] = failed
			workers = append(workers, previous)
			continue
		}
		sameSpec := previous != nil && previous.configuredBy(spec) &&
			(previous.spec == spec || previous.source["version"] == spec.version) && previous.suspension.Load() == nil
		if sameSpec && (previous.shared == nil || previous.running() || previous.guiOnly || previous.problem != "" ||
			previous.peer.stalledWorktree.Load()) {
			workers = append(workers, previous)
			continue
		}
		if ctx.Err() != nil {
			if previous != nil {
				workers = append(workers, previous)
			}
			continue
		}
		plugin := &V2Plugin{spec: spec, source: map[string]string{"type": "local", "path": spec.target}}
		last := previous
		if failed != nil {
			last = failed
		}
		var previousEntry string
		if last != nil && len(last.localSources) > 0 {
			previousEntry = last.localSources[0].Path
		}
		if spec.browser {
			plugin.source = map[string]string{"type": "builtin"}
		} else if !spec.local {
			plugin.source = map[string]string{"type": "package", "target": spec.target}
		}
		local := spec.local && !spec.browser
		reuseShared := scope.process != nil &&
			(previous == nil && local || previous != nil && previous.process == scope.process.worker.process)
		shareWorker := useShared || reuseShared
		var err error
		if previous != nil && local && (previous.running() || previous.guiOnly) {
			err = host.replaceLocalPlugin(directory, scope, previous, plugin, shareWorker, previousEntry)
		} else {
			err = host.start(plugin, directory, spec, scope, shareWorker, previousEntry, nil, nil)
		}
		recovering := sameSpec && previous.shared != nil && !previous.spec.browser && !previous.running()
		if recovering && err == nil && (previous.PermissionHookVersion() != 0 && plugin.PermissionHookVersion() == 0 ||
			previous.EditsAgents() && !plugin.EditsAgents()) {
			stopCtx, cancel := context.WithTimeout(ctx, readyTimeout)
			stopV2Plugins(stopCtx, []*V2Plugin{plugin})
			cancel()
			err = errors.New("restarted V2 plugin did not restore its policy registrations")
		}
		if err != nil {
			plugin.problem = err.Error()
			slog.Warn("V2 plugin failed to activate", "source", spec.target, "error", err)
			if previous != nil && local && (plugin.id == "" || plugin.id == previous.id) &&
				(previous.running() || previous.guiOnly || previous.suspension.Load() != nil ||
					failed != nil && (previous.PermissionHookVersion() != 0 || previous.EditsAgents())) {
				if failures == nil {
					failures = make(map[string]*V2Plugin)
				}
				failures[spec.target] = plugin
				workers = append(workers, previous)
				continue
			}
			if previous != nil && !spec.local && (previous.running() || previous.guiOnly) {
				host.rejectPackage(ctx, spec, previous.source["version"])
				workers = append(workers, previous)
				continue
			}
			if recovering {
				// Keep the failed registration visible so its policy still fails closed.
				workers = append(workers, previous)
				continue
			}
		}
		workers = append(workers, plugin)
		if previous != nil {
			replaced = append(replaced, previous)
		}
	}
	return workers, replaced, failures
}

func (host *V2Host) start(plugin *V2Plugin, directory string, spec v2PluginSpec, scope *v2PluginScope, useShared bool, previousEntry string,
	previous *V2Plugin, beforeSetup func(context.Context) error,
) error {
	lifetime, callbacks := scope.ctx, scope.hooks
	if previousEntry != "" {
		// A worker that times out may never report discovery. Preserve the
		// last known entrypoint and its state at the start of this attempt.
		plugin.localSources = []v2PluginSource{{Path: previousEntry, Digest: pluginSourceDigest(previousEntry)}}
	}
	var events v2PluginEventStreams
	var eventPeer atomic.Pointer[conn]
	timeout := readyTimeout
	if !spec.local {
		timeout = packageTimeout
	}
	ctx, cancel := context.WithTimeout(lifetime, timeout)
	defer cancel()
	request := func(peerContext, callContext context.Context, method string, params json.RawMessage) (any, error) {
		if spec.browser && strings.HasPrefix(method, "browser.") {
			return host.browser(callContext, directory, plugin, method, params)
		}
		if method == "permission.assert" {
			if callbacks.AssertPermission == nil {
				return nil, errors.New("plugin permission service is unavailable")
			}
			return callbacks.AssertPermission(callContext, params)
		}
		if method == "event.next" || method == "event.unsubscribe" {
			var id uint64
			if err := json.Unmarshal(params, &id); err != nil {
				return nil, err
			}
			if method == "event.unsubscribe" {
				events.close(id)
				return nil, nil
			}
			return events.next(callContext, id)
		}
		ctx, cancel := context.WithTimeout(callContext, readyTimeout)
		defer cancel()
		switch method {
		case "location.info":
			if callbacks.LocationInfo == nil {
				return nil, errors.New("plugin location service is unavailable")
			}
			return callbacks.LocationInfo(ctx), nil
		case "event.subscribe":
			var input struct {
				Types []string `json:"types"`
			}
			if err := json.Unmarshal(params, &input); err != nil {
				return nil, err
			}
			if callbacks.SubscribeEvents == nil {
				return nil, errors.New("plugin event service is unavailable")
			}
			return events.open(peerContext, func() (V2PluginEvents, error) {
				return callbacks.SubscribeEvents(input.Types)
			}, func() {
				// A lost move or delete must not leave an attachment running.
				if peer := eventPeer.Load(); peer != nil {
					_ = peer.Close()
				}
			})
		case "session.get", "session.update":
			if callbacks.Session == nil {
				return nil, errors.New("plugin session service is unavailable")
			}
			return callbacks.Session(ctx, method, params)
		case "rpc.emit":
			var event struct {
				RPCID string          `json:"rpcID"`
				Name  string          `json:"name"`
				Data  json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(params, &event); err != nil {
				return nil, err
			}
			if event.RPCID == "" || event.Name == "" || len(event.Data) == 0 {
				return nil, errors.New("invalid plugin RPC event")
			}
			if callbacks.EmitRPC != nil {
				callbacks.EmitRPC("rpc."+event.RPCID+"."+event.Name, event.Data)
			}
			return nil, nil
		case "skill.list":
			if callbacks.ReadSkills != nil {
				return callbacks.ReadSkills()
			}
		case "agent.changed":
			var active bool
			if err := json.Unmarshal(params, &active); err != nil {
				return nil, err
			}
			plugin.agents.Store(active)
			if callbacks.AgentsChanged != nil {
				return nil, callbacks.AgentsChanged()
			}
			return nil, nil
		case "permission.evaluate.changed":
			var version uint64
			if err := json.Unmarshal(params, &version); err != nil {
				return nil, err
			}
			for previous := plugin.permissionHook.Load(); version > previous; previous = plugin.permissionHook.Load() {
				if plugin.permissionHook.CompareAndSwap(previous, version) {
					break
				}
			}
			return nil, nil
		case "skill.changed":
			plugin.skills.Store(true)
			if callbacks.SkillsChanged != nil {
				callbacks.SkillsChanged()
			}
			return nil, nil
		case "integration.changed":
			var active bool
			if err := json.Unmarshal(params, &active); err != nil {
				return nil, err
			}
			plugin.integrations.Store(active)
			if callbacks.IntegrationChanged != nil {
				callbacks.IntegrationChanged()
			}
			return nil, nil
		case "artifact.changed":
			var active bool
			if err := json.Unmarshal(params, &active); err != nil {
				return nil, err
			}
			plugin.artifacts.Store(active)
			if callbacks.ArtifactChanged != nil {
				callbacks.ArtifactChanged()
			}
			return nil, nil
		case "websearch.changed":
			var active bool
			if err := json.Unmarshal(params, &active); err != nil {
				return nil, err
			}
			plugin.webSearch.Store(active)
			if callbacks.WebSearchChanged != nil {
				callbacks.WebSearchChanged()
			}
			return nil, nil
		case "reference.list":
			if callbacks.ReadReferences != nil {
				return callbacks.ReadReferences(), nil
			}
			return nil, nil
		case "reference.changed":
			if callbacks.ReferencesChanged != nil {
				callbacks.ReferencesChanged()
			}
			return nil, nil
		}
		return host.callback(ctx, directory, callbacks.Prompt, method, params)
	}
	var worker v2Worker
	var err error
	if spec.browser {
		worker, err = host.connectBrowserWorker(ctx, lifetime, request)
	} else {
		worker, err = host.pluginWorker(ctx, lifetime, directory, scope, useShared, request)
	}
	if err != nil {
		return err
	}
	plugin.v2Worker = worker
	eventPeer.Store(worker.peer)
	params := map[string]any{"options": json.RawMessage(spec.options)}
	if spec.local && !spec.browser {
		params["directory"] = spec.target
		params["watchSources"] = true
		if previous != nil && worker.process == previous.process && previous.localModule != 0 &&
			previous.spec.options != spec.options {
			params["previousModule"] = previous.localModule
		}
	} else if !spec.local {
		params["package"] = spec.target
	}
	if beforeSetup != nil {
		var report *v2PluginActivation
		report, err = plugin.activation(ctx, "prepare", params)
		if err == nil {
			plugin.setIdentity(report)
			if !plugin.unresolved {
				err = beforeSetup(ctx)
			}
		}
		params = nil
	}
	if err == nil && !plugin.unresolved {
		var report *v2PluginActivation
		report, err = plugin.activation(ctx, "activate", params)
		if err == nil {
			plugin.setIdentity(report)
			plugin.setRegistrations(report)
		}
	}
	if err == nil {
		if plugin.unresolved || !plugin.server && plugin.guiPath != "" {
			// A source with no server entry does not need a live worker.
			stopV2Plugins(ctx, []*V2Plugin{plugin})
			plugin.guiOnly = !plugin.unresolved
		}
		return nil
	}
	if failure, ok := errors.AsType[*rpcError](err); ok {
		var report v2PluginActivation
		if json.Unmarshal(failure.Data, &report) == nil && len(report.Sources) != 0 {
			plugin.setLocalSources(report.Sources)
		}
	}
	plugin.closePeer(ctx, plugin.shared == nil || ctx.Err() != nil)
	return err
}

// Evict runs the location's disposers and stops its workers.
func (host *V2Host) Evict(ctx context.Context, directory string) (bool, error) {
	host.mu.Lock()
	scope := host.scopes[directory]
	if scope == nil {
		host.mu.Unlock()
		return false, nil
	}
	delete(host.scopes, directory)
	host.evicting++
	host.mu.Unlock()
	err := scope.close(ctx)

	host.mu.Lock()
	host.evicting--
	idleBrowser := host.takeIdleBrowser()
	host.mu.Unlock()
	if idleBrowser != nil {
		idleBrowser.close(ctx)
	}
	return true, err
}

func (plugin *V2Plugin) running() bool {
	if plugin.peer == nil || plugin.problem != "" || plugin.suspension.Load() != nil {
		return false
	}
	select {
	case <-plugin.done:
		return false
	case <-plugin.peer.Done():
		return false
	default:
		return true
	}
}

// Methods returns the registered methods of a running plugin.
func (plugin *V2Plugin) Methods() map[string]json.RawMessage {
	if report := plugin.registrations.Load(); report != nil && plugin.running() {
		return report.Methods
	}
	return nil
}

// Worktrees returns strategy IDs in activation order.
func (plugin *V2Plugin) Worktrees() []string {
	if report := plugin.registrations.Load(); report != nil && plugin.running() {
		return report.Worktrees
	}
	return nil
}

// InitializeVCS invokes an initializer only if this worker owns the provider.
func (plugin *V2Plugin) InitializeVCS(ctx context.Context, provider string, scope any) (registered, initialized bool, err error) {
	if report := plugin.registrations.Load(); report == nil || !report.VCSInit || !plugin.running() {
		return false, false, nil
	}
	raw, err := plugin.Call(ctx, "vcs.init", map[string]any{"id": provider, "scope": scope})
	if err != nil {
		return false, false, err
	}
	var result struct {
		Registered  bool `json:"registered"`
		Initialized bool `json:"initialized"`
	}
	err = json.Unmarshal(raw, &result)
	return result.Registered, result.Initialized, err
}

// EditsIntegrations reports whether a live worker has integration transforms.
func (plugin *V2Plugin) EditsIntegrations() bool {
	return plugin.integrations.Load() && plugin.running()
}

// EditsArtifacts reports whether a live worker has artifact providers.
func (plugin *V2Plugin) EditsArtifacts() bool {
	return plugin.artifacts.Load() && plugin.running()
}

// EditsWebSearch reports whether a live worker contributes search providers.
func (plugin *V2Plugin) EditsWebSearch() bool {
	return plugin.webSearch.Load() && plugin.running()
}

// EditsAgents reports whether this worker contributes agent transforms.
func (plugin *V2Plugin) EditsAgents() bool {
	for {
		active := plugin.agents.Load()
		if policy := plugin.suspension.Load(); policy != nil {
			return policy.agents
		}
		if active == plugin.agents.Load() {
			return active
		}
	}
}

// PermissionHookVersion identifies the current evaluate hooks, or zero if inactive.
func (plugin *V2Plugin) PermissionHookVersion() uint64 {
	for {
		version := plugin.permissionHook.Load()
		if policy := plugin.suspension.Load(); policy != nil {
			return policy.permissionHook
		}
		if version == plugin.permissionHook.Load() {
			if version%2 == 0 {
				return 0
			}
			return version
		}
	}
}

// ApplySkills replays the worker's transforms over the current catalog.
func (plugin *V2Plugin) ApplySkills(ctx context.Context, skills []resource.V2Skill) ([]resource.V2Skill, error) {
	if !plugin.skills.Load() || !plugin.running() {
		return skills, nil
	}
	raw, err := plugin.Call(ctx, "skill.apply", skills)
	if err != nil {
		return nil, err
	}
	var result []resource.V2Skill
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// ApplyReferences replays the worker's reference editor over the location's declarations.
func (plugin *V2Plugin) ApplyReferences(ctx context.Context, references []resource.NamedReference) ([]resource.NamedReference, error) {
	if report := plugin.registrations.Load(); report == nil || !report.ReferenceEditor || !plugin.running() {
		return references, nil
	}
	raw, err := plugin.Call(ctx, "reference.apply", references)
	if err != nil {
		return nil, err
	}
	var updated []resource.NamedReference
	if err := json.Unmarshal(raw, &updated); err != nil {
		return nil, err
	}
	return updated, nil
}

// V2WorktreeFailure retains the worker's typed operation error and force hint.
func V2WorktreeFailure(err error) (message string, force *bool, typed bool) {
	failure, ok := errors.AsType[*rpcError](err)
	if !ok {
		return err.Error(), nil, false
	}
	if len(failure.Data) == 0 {
		return failure.Message, nil, false
	}
	var data struct {
		ForceRequired *bool `json:"forceRequired"`
	}
	if err := json.Unmarshal(failure.Data, &data); err != nil {
		return failure.Message, nil, false
	}
	return failure.Message, data.ForceRequired, true
}

// Call invokes a registered contribution over the worker's private pipe.
func (plugin *V2Plugin) Call(ctx context.Context, method string, value any) (json.RawMessage, error) {
	if plugin.suspension.Load() != nil {
		return nil, errors.New("V2 plugin is suspended")
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	return plugin.peer.call(ctx, method, value)
}

// CallEffectRPC keeps long-lived RPCs tied to the caller and worker lifetimes.
func (plugin *V2Plugin) CallEffectRPC(ctx context.Context, method string, payload map[string]any) (json.RawMessage, error) {
	return plugin.peer.call(ctx, "rpc.effect", struct {
		Method  string         `json:"method"`
		Payload map[string]any `json:"payload"`
	}{method, payload})
}

// AwaitOAuth waits for the provider callback for the lifetime of the sign-in attempt.
func (plugin *V2Plugin) AwaitOAuth(ctx context.Context, attemptID string, code *string) (json.RawMessage, error) {
	return plugin.peer.call(ctx, "integration.oauth.result", struct {
		AttemptID string  `json:"attemptID"`
		Code      *string `json:"code,omitempty"`
	}{attemptID, code})
}

// Close allows setup disposers to finish, then reaps the daemon's workers.
func (host *V2Host) Close(ctx context.Context) error {
	host.mu.Lock()
	host.closed = true
	scopes := slices.Collect(maps.Values(host.scopes))
	browserProcess := host.browserProcess
	clear(host.scopes)
	host.mu.Unlock()
	defer host.cancel()
	var shutdown sync.WaitGroup
	for _, scope := range scopes {
		shutdown.Go(func() { _ = scope.close(ctx) })
	}
	shutdown.Wait()
	if browserProcess != nil {
		browserProcess.close(ctx)
	}
	return ctx.Err()
}

func (scope *v2PluginScope) close(ctx context.Context) error {
	defer scope.cancel()
	if scope.ready != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-scope.ready:
		}
	}
	stopV2Plugins(ctx, scope.plugins)
	if scope.process != nil {
		scope.process.close(ctx)
	}
	return ctx.Err()
}

func stopV2Plugins(ctx context.Context, plugins []*V2Plugin) {
	var shutdown sync.WaitGroup
	for _, plugin := range plugins {
		if plugin.process == nil || plugin.guiOnly {
			continue
		}
		shutdown.Go(func() {
			var err error
			if plugin.running() {
				_, err = plugin.peer.call(ctx, "shutdown", nil)
			}
			plugin.closePeer(ctx, ctx.Err() != nil || (err != nil && plugin.shared != nil))
		})
	}
	shutdown.Wait()
}
