package serverv2

import (
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
)

type remoteSkillLocation struct {
	loaded bool
	roots  []string
}

type skillLayers struct {
	core    []resource.V2Skill
	browser []resource.V2Skill
	local   []resource.V2Skill
}

func (routes *configRoutes) skills(directory string) ([]resource.V2Skill, error) {
	scope, err := routes.location(directory)
	if err != nil {
		return nil, err
	}
	skills := scope.skills.Load()
	if skills != nil {
		return *skills, nil
	}
	empty := []resource.V2Skill{}
	if scope.skills.CompareAndSwap(nil, &empty) {
		if plugins := routes.plugins; plugins != nil && plugins.host != nil {
			if err := plugins.host.Start(directory, plugins.callbacks(directory)); err != nil {
				routes.changed()
				return nil, err
			}
		}
		routes.changed()
	}
	return empty, nil
}

func (routes *configRoutes) reloadSkills(directory string, scope *configLocation, entries []config.Entry) {
	if scope.skills.Load() == nil {
		return
	}
	roots := routes.skillRoots(directory, scope, entries)
	if scope.ctx.Err() != nil {
		return
	}
	var watch configWatchSet
	local := resource.LoadV2Skills(roots, func(path string) {
		if routes.watcher == nil {
			return
		}
		routes.trackPath(path, true, &watch)
		if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
			routes.trackPath(resolved, true, &watch)
		}
	})
	routes.releaseWatches(scope.skillWatch)
	scope.skillWatch = watch
	core, browser := builtinSkills(routes.version, entries)
	scope.skillLayers = &skillLayers{core: core, browser: browser, local: local}
	routes.publishSkills(directory, scope)
}

func (routes *configRoutes) pluginSkillsChanged(directory string) {
	routes.mu.Lock()
	scope := routes.scopes[directory]
	routes.mu.Unlock()
	if scope == nil {
		return
	}
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if scope.skillLayers != nil && scope.ctx.Err() == nil {
		routes.publishSkills(directory, scope)
	}
}

func (routes *configRoutes) publishSkills(directory string, scope *configLocation) {
	layers := scope.skillLayers
	// The pinned daemon installs the core skills before configured plugins,
	// then adds the browser skill and discovers filesystem sources.
	skills := layers.core
	if plugins := routes.plugins; plugins != nil && plugins.host != nil {
		for _, plugin := range plugins.host.Current(directory) {
			updated, err := plugin.ApplySkills(scope.ctx, skills)
			if err != nil {
				slog.Warn("apply V2 plugin skills", "error", err)
				continue
			}
			skills = updated
		}
	}
	skills = resource.MergeV2Skills(skills, layers.browser, layers.local)
	previous := scope.skills.Load()
	if !reflect.DeepEqual(*previous, skills) {
		scope.skills.Store(&skills)
		routes.runtime.events.publishVolatile("skill.updated", directory, struct{}{})
	}
}

func (routes *configRoutes) skillRoots(directory string, scope *configLocation, entries []config.Entry) []string {
	sources := resource.V2SkillSources(directory, entries)
	if !slices.Equal(sources, scope.skillSources) {
		scope.skillSources = sources
		clear(scope.remoteSkills)
	}
	var roots []string
	for _, source := range sources {
		if !source.Remote {
			roots = append(roots, source.Target)
			continue
		}
		remote := scope.remoteSkills[source.Target]
		if remote == nil {
			if scope.remoteSkills == nil {
				scope.remoteSkills = make(map[string]*remoteSkillLocation)
			}
			remote = &remoteSkillLocation{}
			scope.remoteSkills[source.Target] = remote
			routes.pulls.Go(func() { routes.pullSkills(scope, source.Target, remote) })
		}
		roots = append(roots, remote.roots...)
	}
	return roots
}

func (routes *configRoutes) pullSkills(scope *configLocation, source string, remote *remoteSkillLocation) {
	roots, err := routes.puller.Pull(scope.ctx, source)
	if scope.ctx.Err() != nil {
		return
	}
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if scope.ctx.Err() != nil || scope.remoteSkills[source] != remote {
		return
	}
	if err != nil {
		slog.Warn("load V2 remote skills", "error", err)
	}
	remote.roots = roots
	remote.loaded = true
	routes.changed()
}

func (routes *configRoutes) listSkills(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	location, directory, ok := catalogLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	skills, err := routes.skills(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, skills})
}

func (routes *configRoutes) skillFile(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	_, directory, ok := catalogLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	id, ok := catalogPathID(w, r, "skillID")
	if !ok {
		return
	}
	parts := strings.SplitN(r.URL.EscapedPath(), "/", 7)
	var raw string
	if len(parts) == 7 {
		raw = parts[6]
	}
	file, err := url.PathUnescape(raw)
	if err != nil || !resource.ValidV2SkillFile(file) {
		writeSkillFileNotFound(w, raw)
		return
	}
	skills, err := routes.skills(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	index := slices.IndexFunc(skills, func(skill resource.V2Skill) bool { return skill.ID == id })
	if index < 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"_tag": "SkillNotFoundError", "skill": id, "message": "Skill not found: " + id,
		})
		return
	}
	if file != "SKILL.md" {
		writeSkillFileNotFound(w, file)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write([]byte(skills[index].Content))
}

func writeSkillFileNotFound(w http.ResponseWriter, path string) {
	writeJSON(w, http.StatusNotFound, map[string]string{
		"_tag": "FileNotFoundError", "path": path, "message": "File not found: " + path,
	})
}
