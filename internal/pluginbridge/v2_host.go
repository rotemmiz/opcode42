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
	Prompt            V2PluginPrompt
	Ready             func()
	ReadSkills        func() (any, error)
	SkillsChanged     func()
	ReadReferences    func() any
	ReferencesChanged func()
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
	ctx       context.Context
	cancel    context.CancelFunc
	ready     chan struct{}
	activated chan struct{}
	plugins   []*V2Plugin
}

// V2Plugin exposes the registered contributions of one scoped worker.
type V2Plugin struct {
	id              string
	source          map[string]string
	problem         string
	methods         map[string]json.RawMessage
	worktrees       []string
	vcsInit         bool
	referenceEditor bool
	skills          atomic.Bool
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
	host.mu.Lock()
	scope := host.scopes[directory]
	host.mu.Unlock()
	if scope != nil {
		select {
		case <-scope.ready:
			return scope.plugins
		default:
		}
	}
	return nil
}

// Start requests activation and returns the completion signal if plugins are configured.
func (host *V2Host) Start(directory string, callbacks V2PluginCallbacks) (<-chan struct{}, error) {
	scope, err := host.startScope(directory, callbacks)
	if err != nil || scope == nil {
		return nil, err
	}
	return scope.ready, nil
}

// Load waits for activation before dispatching a command in the location.
func (host *V2Host) Load(ctx context.Context, directory string, callbacks V2PluginCallbacks) ([]*V2Plugin, error) {
	scope, err := host.startScope(directory, callbacks)
	if err != nil || scope == nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-scope.ready:
		return scope.plugins, nil
	}
}

func (host *V2Host) startScope(directory string, callbacks V2PluginCallbacks) (*v2PluginScope, error) {
	host.mu.Lock()
	scope := host.scopes[directory]
	closed := host.closed
	host.mu.Unlock()
	if closed {
		return nil, context.Canceled
	}
	if scope == nil {
		entries, err := config.LoadEntries(directory)
		if err != nil {
			return nil, err
		}
		specs := v2PluginSpecs(entries, directory)
		if len(specs) == 0 {
			return nil, nil
		}
		host.mu.Lock()
		if host.closed {
			host.mu.Unlock()
			return nil, context.Canceled
		}
		scope = host.scopes[directory]
		if scope == nil {
			ctx, cancel := context.WithCancel(host.ctx)
			scope = &v2PluginScope{ctx: ctx, cancel: cancel, ready: make(chan struct{}), activated: make(chan struct{})}
			host.scopes[directory] = scope
			go host.activate(scope, directory, specs, callbacks)
		}
		host.mu.Unlock()
	}
	return scope, nil
}

type v2PluginSpec struct {
	local   bool
	target  string
	options any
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
			spec := v2PluginSpec{local: local, target: target, options: obj["options"]}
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

func (host *V2Host) activate(scope *v2PluginScope, directory string, specs []v2PluginSpec, callbacks V2PluginCallbacks) {
	defer close(scope.activated)
	for _, spec := range specs {
		if scope.ctx.Err() != nil {
			break
		}
		plugin := &V2Plugin{source: map[string]string{"type": "local", "path": spec.target}}
		if !spec.local {
			plugin.source = map[string]string{"type": "package", "target": spec.target}
			plugin.problem = "Registry plugin resolution is unavailable"
		} else if err := host.start(scope.ctx, plugin, directory, spec, callbacks); err != nil {
			plugin.problem = err.Error()
			slog.Warn("V2 plugin failed to activate", "source", spec.target, "error", err)
		}
		scope.plugins = append(scope.plugins, plugin)
	}
	close(scope.ready)
	if callbacks.Ready != nil && scope.ctx.Err() == nil {
		callbacks.Ready()
	}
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
	activation, err := plugin.peer.call(ctx, "activate", map[string]any{"directory": spec.target, "options": spec.options})
	if err == nil {
		var result struct {
			ID              string                     `json:"pluginID"`
			Methods         map[string]json.RawMessage `json:"methods"`
			Worktrees       []string                   `json:"worktrees"`
			VCSInit         bool                       `json:"vcsInit"`
			ReferenceEditor bool                       `json:"referenceEditor"`
			SkillTransforms bool                       `json:"skillTransforms"`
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

// Close allows setup disposers to finish, then reaps the daemon's workers.
func (host *V2Host) Close(ctx context.Context) error {
	host.mu.Lock()
	host.closed = true
	scopes := slices.Collect(maps.Values(host.scopes))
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
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-scope.activated:
	}
	var shutdown sync.WaitGroup
	for _, plugin := range scope.plugins {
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
	return ctx.Err()
}
