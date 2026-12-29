package pluginbridge

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
)

type v2PluginSource struct {
	Path      string `json:"path"`
	Digest    string `json:"digest"`
	Directory bool   `json:"directory"`
}

// The most recent attempt owns the watch inputs even when an older setup is
// still serving requests. Editing an input can repair a failed discovery.
func (scope *v2PluginScope) localSourceAttempts() []*V2Plugin {
	var attempts []*V2Plugin
	for _, plugin := range scope.plugins {
		if failed := scope.localFailures[plugin.spec.target]; failed != nil {
			plugin = failed
		}
		if len(plugin.localSources) != 0 {
			attempts = append(attempts, plugin)
		}
	}
	return attempts
}

// LocalSourcePaths returns the inputs of settled local plugins. A true value
// identifies a directory whose entries were included in discovery.
func (host *V2Host) LocalSourcePaths(directory string) (map[string]bool, bool) {
	host.mu.Lock()
	defer host.mu.Unlock()
	scope := host.scopes[directory]
	if scope == nil {
		return nil, true
	}
	if pluginPending(scope.ready) {
		return nil, false
	}
	var paths map[string]bool
	for _, plugin := range scope.localSourceAttempts() {
		if paths == nil {
			paths = make(map[string]bool)
		}
		for _, source := range plugin.localSources {
			paths[source.Path] = paths[source.Path] || source.Directory
		}
	}
	return paths, true
}

// RefreshLocalSources queues replacements whose inputs changed after discovery.
func (host *V2Host) RefreshLocalSources(directory string) {
	host.mu.Lock()
	scope := host.scopes[directory]
	if scope == nil || pluginPending(scope.ready) {
		host.mu.Unlock()
		return
	}
	ready, attempts := scope.ready, scope.localSourceAttempts()
	host.mu.Unlock()

	var changed []string
	for _, plugin := range attempts {
		if slices.ContainsFunc(plugin.localSources, func(source v2PluginSource) bool {
			return pluginSourceDigest(source.Path) != source.Digest
		}) {
			changed = append(changed, plugin.spec.target)
		}
	}
	if len(changed) == 0 {
		return
	}

	host.mu.Lock()
	defer host.mu.Unlock()
	if host.scopes[directory] != scope || scope.ready != ready {
		return
	}
	specs := slices.Clone(scope.specs)
	for i, spec := range specs {
		if spec.local && slices.Contains(changed, spec.target) {
			specs[i].sourceRevision++
		}
	}
	scope.specs = specs
	host.queueActivation(directory, scope)
}

// Match the worker's fingerprints, including missing paths and directory
// membership discovered while resolving a local import.
func pluginSourceDigest(path string) string {
	stat, err := os.Stat(path)
	if err != nil {
		return ""
	}
	digest := sha256.New()
	switch {
	case stat.IsDir():
		entries, err := os.ReadDir(path)
		if err != nil {
			return ""
		}
		for _, entry := range entries {
			_, _ = io.WriteString(digest, entry.Name())
			_, _ = io.WriteString(digest, "\x00")
		}
		return "d:" + hex.EncodeToString(digest.Sum(nil))
	case stat.Mode().IsRegular():
		file, err := os.Open(path)
		if err != nil {
			return ""
		}
		defer func() { _ = file.Close() }()
		if _, err := io.Copy(digest, file); err != nil {
			return ""
		}
		return "f:" + hex.EncodeToString(digest.Sum(nil))
	default:
		return ""
	}
}

func (plugin *V2Plugin) setLocalSources(sources []v2PluginSource) {
	plugin.localSources = slices.DeleteFunc(sources, func(source v2PluginSource) bool {
		return !filepath.IsAbs(source.Path)
	})
}
