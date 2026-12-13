package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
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

// V2PluginPrompt admits a plugin prompt in the location of its owning worker.
type V2PluginPrompt func(context.Context, string, json.RawMessage, json.RawMessage) (any, error)

// V2PluginCallbacks binds a worker to the services in its owning location.
type V2PluginCallbacks struct {
	Prompt             V2PluginPrompt
	Ready              func()
	IntegrationChanged func()
	ReadSkills         func() (any, error)
	SkillsChanged      func()
	ReadReferences     func() any
	ReferencesChanged  func()
}

// V2Host owns the lazily started native plugin workers.
type V2Host struct {
	db      *storage.DB
	runtime string
	script  string
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	scopes  map[string]*v2PluginScope
	closed  bool
}

type v2PluginScope struct {
	ctx    context.Context
	cancel context.CancelFunc
	hooks  V2PluginCallbacks
	// The host mutex protects the desired configuration, active workers, and
	// readiness of this location. One goroutine applies changes in order.
	specs   []v2PluginSpec
	plugins []*V2Plugin
	ready   chan struct{}
}

// V2Plugin exposes the registered contributions of one scoped worker.
type V2Plugin struct {
	spec            v2PluginSpec
	id              string
	source          map[string]string
	problem         string
	methods         map[string]json.RawMessage
	worktrees       []string
	vcsInit         bool
	referenceEditor bool
	skills          atomic.Bool
	integrations    atomic.Bool
	peer            *conn
	process         *os.Process
	done            <-chan struct{}
}

// NewV2Host creates the supervisor without starting Bun or reading plugin configuration.
func NewV2Host(db *storage.DB, runtime, script string) *V2Host {
	ctx, cancel := context.WithCancel(context.Background())
	return &V2Host{db: db, runtime: runtime, script: script, ctx: ctx, cancel: cancel,
		scopes: make(map[string]*v2PluginScope)}
}

// Catalog reports registrations for an activated location without activating it.
func (host *V2Host) Catalog(directory string) []any {
	result := []any{}
	for _, worker := range host.Current(directory) {
		state := map[string]string{"status": "active"}
		features := map[string]bool{"server": true}
		if !worker.running() {
			problem := worker.problem
			if problem == "" {
				problem = "Plugin worker exited"
			}
			state = map[string]string{"status": "failed", "error": problem}
			features = map[string]bool{}
		}
		row := map[string]any{"source": worker.source, "features": features, "state": state}
		if worker.id != "" {
			row["id"] = worker.id
		}
		result = append(result, row)
	}
	return result
}

// Current returns the contributions that have finished activating.
func (host *V2Host) Current(directory string) []*V2Plugin {
	workers, _, _ := host.Snapshot(directory)
	return workers
}

// Snapshot pairs visible contributions with their activation state.
func (host *V2Host) Snapshot(directory string) ([]*V2Plugin, <-chan struct{}, bool) {
	host.mu.Lock()
	defer host.mu.Unlock()
	scope := host.scopes[directory]
	if scope == nil {
		return nil, nil, true
	}
	if pluginPending(scope.ready) {
		var retained []*V2Plugin
		for _, worker := range scope.plugins {
			if slices.Contains(scope.specs, worker.spec) {
				retained = append(retained, worker)
			}
		}
		return retained, scope.ready, false
	}
	return scope.plugins, scope.ready, true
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
		host.updateScope(directory, scope, v2PluginSpecs(entries(), directory))
	}
	return scope, nil
}

// Refresh reconciles an already requested location with its watched configuration.
func (host *V2Host) Refresh(directory string, entries []config.Entry) {
	host.mu.Lock()
	defer host.mu.Unlock()
	if scope := host.scopes[directory]; scope != nil && !host.closed {
		host.updateScope(directory, scope, v2PluginSpecs(entries, directory))
	}
}

func (host *V2Host) updateScope(directory string, scope *v2PluginScope, specs []v2PluginSpec) {
	if slices.Equal(scope.specs, specs) {
		return
	}
	scope.specs = specs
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
	target  string
	options string
}

func v2PluginSpecs(entries []config.Entry, directory string) []v2PluginSpec {
	var specs []v2PluginSpec
	indices := map[string]int{}
	for _, entry := range entries {
		items, _ := entry.Info["plugins"].([]any)
		for _, item := range items {
			obj, _ := item.(map[string]any)
			target, _ := obj["package"].(string)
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
			options, _ := obj["options"].(map[string]any)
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
	return specs
}

func (host *V2Host) activate(directory string, scope *v2PluginScope) {
	var replacedIntegrations bool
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
			if slices.Contains(specs, worker.spec) {
				retained = append(retained, worker)
			} else {
				retired = append(retired, worker)
				replacedIntegrations = replacedIntegrations || worker.EditsIntegrations()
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
		workers = host.activatePlugins(scope.ctx, directory, specs, retained, scope.hooks)

		host.mu.Lock()
		scope.plugins = workers
		evicted := host.scopes[directory] != scope
		settled := evicted || slices.Equal(scope.specs, specs)
		if settled {
			close(scope.ready)
		}
		host.mu.Unlock()
		if settled {
			if !evicted {
				if scope.hooks.Ready != nil {
					scope.hooks.Ready()
				}
				if scope.hooks.IntegrationChanged != nil &&
					(replacedIntegrations || slices.ContainsFunc(workers, (*V2Plugin).EditsIntegrations)) {
					scope.hooks.IntegrationChanged()
				}
			}
			return
		}
	}
}

func (host *V2Host) activatePlugins(ctx context.Context, directory string, specs []v2PluginSpec, retained []*V2Plugin, callbacks V2PluginCallbacks) []*V2Plugin {
	workers := make([]*V2Plugin, 0, len(specs))
	for _, spec := range specs {
		at := slices.IndexFunc(retained, func(worker *V2Plugin) bool { return worker.spec == spec })
		if at >= 0 {
			workers = append(workers, retained[at])
			continue
		}
		if ctx.Err() != nil {
			continue
		}
		plugin := &V2Plugin{spec: spec, source: map[string]string{"type": "local", "path": spec.target}}
		if !spec.local {
			plugin.source = map[string]string{"type": "package", "target": spec.target}
			plugin.problem = "Registry plugin resolution is unavailable"
		} else if err := host.start(ctx, plugin, directory, spec, callbacks); err != nil {
			plugin.problem = err.Error()
			slog.Warn("V2 plugin failed to activate", "source", spec.target, "error", err)
		}
		workers = append(workers, plugin)
	}
	return workers
}

func (host *V2Host) start(lifetime context.Context, plugin *V2Plugin, directory string, spec v2PluginSpec, callbacks V2PluginCallbacks) error {
	if host.script == "" {
		return errors.New("V2 plugin host is unavailable")
	}
	runtime, err := exec.LookPath(host.runtime)
	if err != nil {
		return err
	}
	if runtime, err = filepath.Abs(runtime); err != nil {
		return err
	}
	script, err := filepath.Abs(host.script)
	if err != nil {
		return err
	}
	command := exec.CommandContext(lifetime, runtime, "run", "--no-install", script, "--framed")
	command.Dir = directory
	command.Env = slices.DeleteFunc(command.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "OPENCODE_PASSWORD=")
	})
	command.Stderr = os.Stderr
	childInput, input, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = childInput.Close() }()
	output, childOutput, err := os.Pipe()
	if err != nil {
		_ = input.Close()
		return err
	}
	defer func() { _ = childOutput.Close() }()
	command.Stdin, command.Stdout = childInput, childOutput
	stream := v2WorkerStream{input: input, output: output}
	if err := command.Start(); err != nil {
		_ = stream.Close()
		return err
	}
	plugin.process = command.Process
	done := make(chan struct{})
	plugin.done = done
	peerContext, peerStop := context.WithCancel(lifetime)
	plugin.peer = newPeer(stream, nil, nil, func(method string, params json.RawMessage) (any, error) {
		ctx, cancel := context.WithTimeout(peerContext, readyTimeout)
		defer cancel()
		switch method {
		case "skill.list":
			if callbacks.ReadSkills != nil {
				return callbacks.ReadSkills()
			}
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
	})
	go func() {
		_ = command.Wait()
		close(done)
	}()
	go func() {
		defer peerStop()
		select {
		case <-done:
			_ = stream.Close()
		case <-plugin.peer.Done():
			_ = plugin.process.Kill()
		}
	}()
	_ = childInput.Close()
	_ = childOutput.Close()
	ctx, cancel := context.WithTimeout(lifetime, readyTimeout)
	defer cancel()
	activation, err := plugin.peer.call(ctx, "activate", map[string]any{"directory": spec.target, "options": json.RawMessage(spec.options)})
	if err == nil {
		var result struct {
			ID                    string                     `json:"pluginID"`
			Methods               map[string]json.RawMessage `json:"methods"`
			Worktrees             []string                   `json:"worktrees"`
			VCSInit               bool                       `json:"vcsInit"`
			ReferenceEditor       bool                       `json:"referenceEditor"`
			SkillTransforms       bool                       `json:"skillTransforms"`
			IntegrationTransforms bool                       `json:"integrationTransforms"`
		}
		err = json.Unmarshal(activation, &result)
		if err == nil && result.ID == "" {
			err = errors.New("V2 plugin host did not return a plugin ID")
		}
		if err == nil {
			plugin.id, plugin.methods = result.ID, result.Methods
			plugin.worktrees = result.Worktrees
			plugin.vcsInit = result.VCSInit
			plugin.referenceEditor = result.ReferenceEditor
			plugin.integrations.Store(result.IntegrationTransforms)
			if result.SkillTransforms {
				plugin.skills.Store(true)
			}
			return nil
		}
	}
	_ = plugin.process.Kill()
	<-done
	_ = plugin.peer.rw.Close()
	return err
}

// Evict runs the location's disposers and stops its workers.
func (host *V2Host) Evict(ctx context.Context, directory string) (bool, error) {
	host.mu.Lock()
	scope := host.scopes[directory]
	delete(host.scopes, directory)
	host.mu.Unlock()
	if scope == nil {
		return false, nil
	}
	return true, scope.close(ctx)
}

type v2WorkerStream struct {
	input  *os.File
	output *os.File
}

func (stream v2WorkerStream) Read(data []byte) (int, error)  { return stream.output.Read(data) }
func (stream v2WorkerStream) Write(data []byte) (int, error) { return stream.input.Write(data) }
func (stream v2WorkerStream) Close() error {
	return errors.Join(stream.input.Close(), stream.output.Close())
}

func (stream v2WorkerStream) SetWriteDeadline(deadline time.Time) error {
	return stream.input.SetWriteDeadline(deadline)
}

func (plugin *V2Plugin) running() bool {
	if plugin.peer == nil || plugin.problem != "" {
		return false
	}
	select {
	case <-plugin.peer.Done():
		return false
	default:
		return true
	}
}

// Methods returns the registered methods of a running plugin.
func (plugin *V2Plugin) Methods() map[string]json.RawMessage {
	if !plugin.running() {
		return nil
	}
	return plugin.methods
}

// Worktrees returns strategy IDs in activation order.
func (plugin *V2Plugin) Worktrees() []string {
	if !plugin.running() {
		return nil
	}
	return plugin.worktrees
}

// InitializeVCS invokes an initializer only if this worker owns the provider.
func (plugin *V2Plugin) InitializeVCS(ctx context.Context, provider string, scope any) (registered, initialized bool, err error) {
	if !plugin.vcsInit || !plugin.running() {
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
	if !plugin.referenceEditor || !plugin.running() {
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
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	return plugin.peer.call(ctx, method, value)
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
	clear(host.scopes)
	host.mu.Unlock()
	defer host.cancel()
	var shutdown sync.WaitGroup
	for _, scope := range scopes {
		shutdown.Go(func() { _ = scope.close(ctx) })
	}
	shutdown.Wait()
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
	return ctx.Err()
}

func stopV2Plugins(ctx context.Context, plugins []*V2Plugin) {
	var shutdown sync.WaitGroup
	for _, plugin := range plugins {
		if plugin.process == nil {
			continue
		}
		shutdown.Go(func() {
			if plugin.running() {
				_, _ = plugin.peer.call(ctx, "shutdown", nil)
			}
			_ = plugin.peer.rw.Close()
			select {
			case <-ctx.Done():
				_ = plugin.process.Kill()
			case <-plugin.done:
			}
		})
	}
	shutdown.Wait()
}
