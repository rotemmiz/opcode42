package serverv2

import (
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
)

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
	var watch configWatchSet
	skills := resource.LoadV2Skills(directory, entries, builtinSkills(routes.version, entries), func(path string) {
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
	if err != nil || !validSkillFile(file) {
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

func validSkillFile(path string) bool {
	if strings.ContainsAny(path, "\\?#\x00") || filepath.IsAbs(path) {
		return false
	}
	if address, err := url.Parse(path); err != nil || address.IsAbs() {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\\x00") {
			return false
		}
	}
	return true
}

func writeSkillFileNotFound(w http.ResponseWriter, path string) {
	writeJSON(w, http.StatusNotFound, map[string]string{
		"_tag": "FileNotFoundError", "path": path, "message": "File not found: " + path,
	})
}
