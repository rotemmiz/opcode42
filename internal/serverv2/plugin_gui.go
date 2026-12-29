package serverv2

import (
	"maps"
	"net/http"
	"path/filepath"
	"slices"
)

func (routes *pluginRoutes) gui(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	ids := slices.Collect(formValues(r.URL.RawQuery, "id"))
	if len(ids) != 1 {
		reason := "Expected string"
		if len(ids) == 0 {
			reason = "Missing key"
		}
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "id", reason))
		return
	}
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	id := ids[0]
	if routes.host != nil {
		result, found, err := routes.host.GUI(directory, id)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		if found {
			writeJSON(w, http.StatusOK, scopedCatalog{location, result})
			return
		}
	}
	writeJSON(w, http.StatusNotFound, struct {
		apiError
		PluginID string `json:"pluginID"`
	}{apiError{"PluginNotFoundError", "No active plugin with a ./gui-experimental bundle: " + id}, id})
}

func (routes *configRoutes) trackReadyPlugins(directory string) {
	routes.mu.Lock()
	scope := routes.scopes[directory]
	routes.mu.Unlock()
	if scope == nil {
		return
	}
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if scope.ctx.Err() == nil {
		routes.trackPluginGUI(directory, scope)
		routes.trackPluginSources(directory, scope)
	}
}

// trackPluginGUI shares each location's config watcher. A changed bundle
// announces a new revision without evicting its server worker or registrations.
func (routes *configRoutes) trackPluginGUI(directory string, scope *configLocation) bool {
	if routes.watcher == nil || routes.plugins == nil || routes.plugins.host == nil {
		return false
	}
	var revisions map[string]string
	for _, plugin := range routes.plugins.host.Current(directory) {
		path := plugin.GUIPath()
		if path == "" {
			continue
		}
		if revisions == nil {
			revisions = make(map[string]string)
		}
		bundle, _ := plugin.ReadGUI()
		revisions[path] = bundle.Revision
		if target, err := filepath.EvalSymlinks(path); err == nil {
			revisions[target] = bundle.Revision
		}
	}
	if maps.Equal(scope.guiRevisions, revisions) {
		return false
	}
	var watches configWatchSet
	var changed bool
	for path, revision := range revisions {
		routes.trackPath(path, false, &watches)
		if previous, ok := scope.guiRevisions[path]; ok && previous != revision {
			changed = true
		}
	}
	routes.releaseWatches(scope.guiWatch)
	scope.guiWatch, scope.guiRevisions = watches, revisions
	return changed
}
