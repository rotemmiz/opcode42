package serverv2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/mcp"
	"github.com/rotemmiz/opcode42/internal/resource"
)

type remoteSkillLocation struct {
	loaded bool
	roots  []string
	done   chan struct{}
}

type skillLayers struct {
	core    []resource.V2Skill
	browser []resource.V2Skill
	local   []resource.V2Skill
	mcp     bool
	pending []<-chan struct{}
}

type skillSnapshot struct {
	rows        []resource.V2Skill
	mcp         map[string]mcp.Skill
	initialized bool
	pending     []<-chan struct{}
}

func (snapshot *skillSnapshot) skill(id string) (resource.V2Skill, bool) {
	for _, skill := range snapshot.rows {
		if skill.ID == id {
			return skill, true
		}
	}
	return resource.V2Skill{}, false
}

func (snapshot *skillSnapshot) hasMCPSkill(skill mcp.Skill) bool {
	current, ok := snapshot.mcp[skill.ID]
	return ok && current.ServerName() == skill.ServerName() && current.URI() == skill.URI()
}

func (routes *configRoutes) skills(directory string) (*skillSnapshot, error) {
	scope, err := routes.location(directory)
	if err != nil {
		return nil, err
	}
	return routes.activateSkills(directory, scope)
}

func (routes *configRoutes) activateSkills(directory string, scope *configLocation) (*skillSnapshot, error) {
	if skills := scope.skills.Load(); skills != nil {
		return skills, nil
	}
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if skills := scope.skills.Load(); skills != nil {
		return skills, nil
	}
	empty := &skillSnapshot{rows: []resource.V2Skill{}}
	var err error
	if plugins := routes.plugins; plugins != nil && plugins.host != nil {
		scope.pluginReady, err = plugins.host.Start(directory, plugins.callbacks(directory))
	}
	scope.skills.Store(empty)
	routes.changed()
	return empty, err
}

func (routes *configRoutes) reloadSkills(directory string, scope *configLocation, entries []config.Entry) {
	if scope.skills.Load() == nil {
		return
	}
	roots, pending := routes.skillRoots(directory, scope, entries)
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
	scope.skillLayers = &skillLayers{
		core: core, browser: browser, local: local, mcp: mcpSkillFlag(config.EntryDocuments(entries)), pending: pending,
	}
	routes.publishSkills(directory, scope)
}

func (routes *configRoutes) refreshSkillSnapshot(directory string) {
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
	pending := layers.pending
	if ready := scope.pluginReady; ready != nil {
		select {
		case <-ready:
		default:
			pending = append(slices.Clone(pending), ready)
		}
	}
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
	snapshot := skillSnapshot{rows: skills, initialized: true, pending: pending}
	if layers.mcp {
		if location, err := routes.runtime.scope(directory); err == nil {
			snapshot.addMCPSkills(location.manager.SkillCatalog())
		}
	}
	previous := scope.skills.Load()
	scope.skills.Store(&snapshot)
	if !reflect.DeepEqual(previous.rows, snapshot.rows) {
		routes.runtime.events.publishVolatile("skill.updated", directory, struct{}{})
	}
}

func (snapshot *skillSnapshot) addMCPSkills(skills []mcp.Skill) {
	if len(skills) == 0 {
		return
	}
	registered := make(map[string]bool, len(snapshot.rows))
	for _, row := range snapshot.rows {
		registered[row.ID] = true
	}
	snapshot.mcp = make(map[string]mcp.Skill)
	for _, skill := range skills {
		if registered[skill.ID] {
			continue
		}
		registered[skill.ID] = true
		snapshot.mcp[skill.ID] = skill
		snapshot.rows = append(snapshot.rows, resource.V2Skill{
			ID: skill.ID, Name: skill.ID, Description: &skill.Description,
			Path: "skill://" + skill.ID + "/SKILL.md", Content: skill.ManifestContent(),
		})
	}
}

func (routes *configRoutes) skillRoots(directory string, scope *configLocation, entries []config.Entry) ([]string, []<-chan struct{}) {
	sources := resource.V2SkillSources(directory, entries)
	if !slices.Equal(sources, scope.skillSources) {
		scope.skillSources = sources
		clear(scope.remoteSkills)
	}
	var roots []string
	var pending []<-chan struct{}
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
			remote = &remoteSkillLocation{done: make(chan struct{})}
			scope.remoteSkills[source.Target] = remote
			routes.pulls.Go(func() { routes.pullSkills(scope, source.Target, remote) })
		}
		if !remote.loaded {
			pending = append(pending, remote.done)
		}
		roots = append(roots, remote.roots...)
	}
	return roots, pending
}

func (routes *configRoutes) pullSkills(scope *configLocation, source string, remote *remoteSkillLocation) {
	defer close(remote.done)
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
	writeJSON(w, http.StatusOK, scopedCatalog{location, skills.rows})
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
	skill, found := skills.skill(id)
	if !found {
		writeSkillNotFound(w, id)
		return
	}
	var data []byte
	if remote, ok := skills.mcp[id]; ok {
		data, err = routes.readMCPSkill(r.Context(), directory, remote, file)
		switch {
		case errors.Is(err, mcp.ErrSkillFileNotFound):
			writeSkillFileNotFound(w, file)
			return
		case err != nil:
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"_tag": "SkillLoadError", "skill": id,
				"message": fmt.Sprintf("Failed to load %s of skill %s: %s", file, id, err),
			})
			return
		}
	} else if file != "SKILL.md" {
		writeSkillFileNotFound(w, file)
		return
	} else {
		data = []byte(skill.Content)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(data)
}

func writeSkillNotFound(w http.ResponseWriter, id string) {
	writeJSON(w, http.StatusNotFound, map[string]string{
		"_tag": "SkillNotFoundError", "skill": id, "message": "Skill not found: " + id,
	})
}

func (routes *configRoutes) readMCPSkill(ctx context.Context, directory string, skill mcp.Skill, file string) ([]byte, error) {
	data, loaded, err := skill.Read(ctx, file)
	if errors.Is(err, mcp.ErrSkillOffline) {
		replacement := routes.runtime.reconnectSkill(ctx, directory, skill, err)
		data, loaded, err = replacement.Read(ctx, file)
	}
	if loaded && file == "SKILL.md" {
		routes.refreshSkillSnapshot(directory)
	}
	return data, err
}

func writeSkillFileNotFound(w http.ResponseWriter, path string) {
	writeJSON(w, http.StatusNotFound, map[string]string{
		"_tag": "FileNotFoundError", "path": path, "message": "File not found: " + path,
	})
}
