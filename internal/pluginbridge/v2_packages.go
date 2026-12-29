package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const packageTimeout = 2 * time.Minute

type v2PackageState struct {
	gate     chan struct{}
	version  string
	outdated bool
	updating bool
}

func (host *V2Host) workerCommand(ctx context.Context, directory string, flags []string, args ...string) (*exec.Cmd, error) {
	if host.script == "" {
		return nil, errors.New("V2 plugin host is unavailable")
	}
	runtime, err := exec.LookPath(host.runtime)
	if err != nil {
		return nil, err
	}
	runtime, err = filepath.Abs(runtime)
	if err != nil {
		return nil, err
	}
	script, err := filepath.Abs(host.script)
	if err != nil {
		return nil, err
	}
	run := append([]string{"run", "--no-install"}, flags...)
	command := exec.CommandContext(ctx, runtime, append(append(run, script), args...)...)
	command.Dir = directory
	command.Env = slices.DeleteFunc(command.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "OPENCODE_PASSWORD=")
	})
	return command, nil
}

func (host *V2Host) packageCommand(ctx context.Context, action string, args ...string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, packageTimeout)
	defer cancel()
	command, err := host.workerCommand(ctx, "", nil, append([]string{"--package", action}, args...)...)
	if err != nil {
		return nil, err
	}
	output, err := command.Output()
	if err != nil {
		return nil, err
	}
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(output, &response); err != nil {
		return nil, err
	}
	if response.Error != "" {
		return nil, errors.New(response.Error)
	}
	return response.Result, nil
}

// PackageTargets lists distinct package targets visible in one location.
func (host *V2Host) PackageTargets(directory string) []string {
	var targets []string
	for _, plugin := range host.Current(directory) {
		if !plugin.spec.local && !slices.Contains(targets, plugin.spec.target) {
			targets = append(targets, plugin.spec.target)
		}
	}
	return targets
}

func (host *V2Host) packageSource(plugin *V2Plugin) any {
	if plugin.spec.local {
		return plugin.source
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	state := host.packages[plugin.spec.target]
	if state == nil || !state.outdated && !state.updating {
		return plugin.source
	}
	source := make(map[string]any, len(plugin.source)+2)
	for key, value := range plugin.source {
		source[key] = value
	}
	if state.outdated {
		source["outdated"] = true
	}
	if state.updating {
		source["updating"] = true
	}
	return source
}

func (host *V2Host) withPackage(ctx context.Context, target string, run func(context.Context) error) error {
	host.mu.Lock()
	state := host.packages[target]
	if state == nil {
		state = &v2PackageState{gate: make(chan struct{}, 1)}
		host.packages[target] = state
	}
	host.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(host.ctx, cancel)
	defer stop()
	defer cancel()
	select {
	case state.gate <- struct{}{}:
		defer func() { <-state.gate }()
		return run(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CheckPackage refreshes the availability flag, retaining it on registry errors.
func (host *V2Host) CheckPackage(ctx context.Context, target string) {
	err := host.withPackage(ctx, target, func(ctx context.Context) error {
		raw, err := host.packageCommand(ctx, "check", target)
		if err != nil {
			return err
		}
		var outdated bool
		if err := json.Unmarshal(raw, &outdated); err != nil {
			return err
		}
		host.packageChanged(target, &outdated, false, "")
		return nil
	})
	if err != nil && ctx.Err() == nil && host.ctx.Err() == nil {
		slog.Warn("check V2 plugin package", "target", target, "error", err)
	}
}

// UpdatePackage installs a new generation and asks each active location to reload it.
func (host *V2Host) UpdatePackage(ctx context.Context, target string) error {
	return host.withPackage(ctx, target, func(ctx context.Context) error {
		host.packageChanged(target, nil, true, "")
		raw, err := host.packageCommand(ctx, "update", target)
		var installed struct {
			Version string `json:"version"`
		}
		if err == nil {
			err = json.Unmarshal(raw, &installed)
		}
		if err != nil {
			host.packageChanged(target, nil, false, "")
			return err
		}
		outdated := false
		host.packageChanged(target, &outdated, false, installed.Version)
		return nil
	})
}

func (host *V2Host) packageChanged(target string, outdated *bool, updating bool, version string) {
	host.mu.Lock()
	state := host.packages[target]
	changed := state.updating != updating || outdated != nil && state.outdated != *outdated
	state.updating = updating
	if outdated != nil {
		state.outdated = *outdated
	}
	reload := version != "" && version != state.version
	if reload {
		state.version = version
	}
	var callbacks []func()
	for directory, scope := range host.scopes {
		if !slices.ContainsFunc(scope.specs, func(spec v2PluginSpec) bool { return !spec.local && spec.target == target }) {
			continue
		}
		if reload {
			host.updateScope(directory, scope, scope.specs)
		}
		if changed && scope.hooks.Ready != nil {
			callbacks = append(callbacks, scope.hooks.Ready)
		}
	}
	host.mu.Unlock()
	for _, callback := range callbacks {
		callback()
	}
}

func (host *V2Host) rejectPackage(ctx context.Context, spec v2PluginSpec, previous string) {
	result, err := host.packageCommand(ctx, "reject", spec.target, spec.version)
	if err != nil && ctx.Err() == nil {
		slog.Warn("V2 plugin rollback failed", "source", spec.target, "error", err)
	}
	if string(result) != "true" {
		return
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if state := host.packages[spec.target]; state != nil && state.version == spec.version {
		state.version = previous
		for directory, scope := range host.scopes {
			host.updateScope(directory, scope, scope.specs)
		}
	}
}
