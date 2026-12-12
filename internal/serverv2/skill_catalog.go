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
		routes.changed()
	}
	return empty, nil
}

func (routes *configRoutes) reloadSkills(directory string, scope *configLocation, entries []config.Entry) {
	previous := scope.skills.Load()
	if previous == nil {
		return
	}
	roots := routes.skillRoots(directory, scope, entries)
	if scope.ctx.Err() != nil {
		return
	}
	var watch configWatchSet
	skills := resource.LoadV2Skills(roots, builtinSkills(routes.version, entries), func(path string) {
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
