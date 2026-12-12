package serverv2

import (
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
	"github.com/rotemmiz/opcode42/internal/v2provider"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type scopedCatalog struct {
	Location sessionLocation `json:"location"`
	Data     any             `json:"data"`
}

type catalogRoutes struct {
	cwd      string
	provider *v2provider.Resolver
	plugins  *pluginRoutes
}

func (routes catalogRoutes) providers(w http.ResponseWriter, r *http.Request) {
	id, valid := catalogPathID(w, r, "providerID")
	if !valid {
		return
	}
	if id != "" {
		location, directory, ok := routes.location(w, r)
		if !ok || !validCatalogItemQuery(w, r) {
			return
		}
		documents, err := config.LoadV2Documents(directory)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		permission, err := loadPermissionConfig(documents)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		if permissionRuleEffect(permission.policies, "provider.use", id) == permissionDeny {
			writeCatalogNotFound(w, "provider", id)
			return
		}
		item := routes.provider.Provider(r.Context(), config.MergeDocuments(documents), id)
		if item == nil {
			writeCatalogNotFound(w, "provider", id)
			return
		}
		integration, _ := item["integrationID"].(string)
		if integration == "" {
			integration = id
		}
		if permissionRuleEffect(permission.policies, "integration.use", integration) == permissionDeny {
			writeCatalogNotFound(w, "provider", id)
			return
		}
		writeJSON(w, http.StatusOK, scopedCatalog{location, item})
		return
	}
	location, inventory, ok := routes.inventory(w, r)
	if ok {
		writeJSON(w, http.StatusOK, scopedCatalog{location, inventory.Providers})
	}
}

func (routes catalogRoutes) models(w http.ResponseWriter, r *http.Request) {
	location, inventory, ok := routes.inventory(w, r)
	if !ok {
		return
	}
	types := slices.Collect(formValues(r.URL.RawQuery, "types"))
	if len(types) == 0 {
		types = []string{"chat"}
	}
	models := slices.DeleteFunc(inventory.Models, func(model map[string]any) bool {
		kind, _ := model["type"].(string)
		if kind == "" {
			kind = "chat"
		}
		return !slices.Contains(types, kind)
	})
	writeJSON(w, http.StatusOK, scopedCatalog{location, models})
}

func (routes catalogRoutes) defaultModel(w http.ResponseWriter, r *http.Request) {
	location, inventory, ok := routes.inventory(w, r)
	if ok {
		writeJSON(w, http.StatusOK, scopedCatalog{location, inventory.Default})
	}
}

func (routes catalogRoutes) inventory(w http.ResponseWriter, r *http.Request) (sessionLocation, v2provider.Inventory, bool) {
	location, directory, ok := routes.location(w, r)
	if !ok {
		return sessionLocation{}, v2provider.Inventory{}, false
	}
	cfg, err := config.LoadV2(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return sessionLocation{}, v2provider.Inventory{}, false
	}
	return location, routes.provider.Inventory(r.Context(), cfg), true
}

func (routes catalogRoutes) agents(w http.ResponseWriter, r *http.Request) {
	requested, valid := catalogPathID(w, r, "agentID")
	if !valid {
		return
	}
	location, directory, ok := routes.location(w, r)
	if !ok || (requested != "" && !validCatalogItemQuery(w, r)) {
		return
	}
	documents, err := config.LoadV2Documents(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	permission, err := loadPermissionConfig(documents)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	cfg := config.MergeDocuments(documents)
	profiles := map[string]resource.Agent{}
	for _, agent := range resource.LoadAgents(directory, cfg) {
		profiles[agent.Name] = agent
	}
	for id := range permission.agents {
		if _, exists := profiles[id]; !exists {
			profiles[id] = resource.Agent{Name: id}
		}
	}
	agents := make([]map[string]any, 0, len(profiles))
	for _, id := range slices.Sorted(maps.Keys(profiles)) {
		if requested != "" && requested != id {
			continue
		}
		entry := v2provider.AgentSettings(cfg, id)
		if entry["disable"] == true || entry["disabled"] == true {
			continue
		}
		profile := profiles[id]
		mode, hidden, name := profile.Mode, profile.Hidden, id
		policy, configured := permission.agents[id]
		if configured {
			mode, hidden = policy.mode, policy.hidden
		}
		if profile.Native {
			name = strings.ToUpper(id[:1]) + id[1:]
		}
		request, _ := entry["request"].(map[string]any)
		settings := map[string]any{}
		for _, field := range []string{"settings", "headers", "body"} {
			value, _ := request[field].(map[string]any)
			if value == nil {
				value = map[string]any{}
			}
			settings[field] = value
		}
		row := map[string]any{"id": id, "name": name, "request": settings, "mode": mode, "hidden": hidden,
			"permissions": permission.agentRules(id, configured)}
		if model := v2provider.AgentModel(profile, entry); model != nil {
			row["model"] = model
		}
		for field, value := range map[string]string{"description": profile.Description, "system": profile.Prompt, "color": profile.Color} {
			if value != "" {
				row[field] = value
			}
		}
		if profile.Steps != nil {
			row["steps"] = *profile.Steps
		}
		for _, field := range []string{"name", "description", "system", "instructions", "color", "steps"} {
			if value, ok := entry[field]; ok {
				row[field] = value
			}
		}
		agents = append(agents, row)
	}
	if requested == "" {
		writeJSON(w, http.StatusOK, scopedCatalog{location, agents})
	} else if len(agents) != 0 {
		writeJSON(w, http.StatusOK, scopedCatalog{location, agents[0]})
	} else {
		writeCatalogNotFound(w, "agent", requested)
	}
}

func (routes catalogRoutes) location(w http.ResponseWriter, r *http.Request) (sessionLocation, string, bool) {
	return catalogLocation(w, r, routes.cwd)
}

func catalogLocation(w http.ResponseWriter, r *http.Request, cwd string) (sessionLocation, string, bool) {
	requested := normalizeRequestedDirectory(requestDirectory(r, cwd))
	if !filepath.IsAbs(requested) {
		writeJSON(w, http.StatusNotFound, locationNotFound{
			Tag: "LocationNotFoundError", Location: map[string]string{"directory": requested},
			Message: "Location not found: " + requested,
		})
		return sessionLocation{}, "", false
	}
	location, directory, ok := nativeWorkspaceLocation(w, r, cwd)
	if !ok {
		return sessionLocation{}, "", false
	}
	return location, worktree.Resolve(directory), true
}

func wireConfigEntries(entries []config.Entry) []config.Entry {
	wire := slices.Clone(entries)
	for i := range wire {
		if wire[i].Type == "document" {
			wire[i].Info = nativeConfigDocument(wire[i].Info)
		}
	}
	return wire
}

func nativeConfigDocument(document map[string]any) map[string]any {
	const fields = "$schema shell model default_agent update share enterprise username timezone automations permissions policies agents snapshots watcher formatter lsp media tool_output mcp compaction skills commands instructions references websearch plugins worktree warming providers experimental"
	info := map[string]any{}
	for field := range strings.FieldsSeq(fields) {
		if value, exists := document[field]; exists {
			info[field] = value
		}
	}
	if model, exists := info["model"]; exists {
		info["model"] = configModelRef(model)
	}
	rawAgents, _ := info["agents"].(map[string]any)
	agents := make(map[string]any, len(rawAgents))
	for name, raw := range rawAgents {
		configured, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		agent := map[string]any{}
		for field := range strings.FieldsSeq("model request system description mode hidden color steps disabled permissions") {
			if value, exists := configured[field]; exists {
				agent[field] = value
			}
		}
		if model, exists := agent["model"]; exists {
			agent["model"] = configModelRef(model)
		}
		agents[name] = agent
	}
	if _, exists := agents["title"]; !exists {
		legacyAgents, _ := document["agent"].(map[string]any)
		legacyTitle, _ := legacyAgents["title"].(map[string]any)
		model, ok := legacyTitle["model"].(string)
		if !ok {
			model, ok = document["small_model"].(string)
		}
		if ok {
			agents["title"] = map[string]any{"model": configModelRef(model)}
		}
	}
	if len(agents) != 0 || rawAgents != nil {
		info["agents"] = agents
	}
	return info
}

func configModelRef(value any) any {
	model, ok := value.(string)
	if !ok {
		return value
	}
	provider, name, _ := strings.Cut(model, "/")
	name, variant, _ := strings.Cut(name, "#")
	if provider == "" || name == "" {
		return value
	}
	ref := map[string]string{"providerID": provider, "model": name}
	if variant != "" {
		ref["variant"] = variant
	}
	return ref
}

func catalogPathID(w http.ResponseWriter, r *http.Request, key string) (string, bool) {
	value, err := url.PathUnescape(chi.URLParam(r, key))
	if err != nil || !utf8.ValidString(value) {
		notFound(w, r)
		return "", false
	}
	return value, true
}

func validCatalogItemQuery(w http.ResponseWriter, r *http.Request) bool {
	for range formValues(r.URL.RawQuery, "location") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "location", "Expected object"))
		return false
	}
	return true
}

func writeCatalogNotFound(w http.ResponseWriter, kind, id string) {
	label := strings.ToUpper(kind[:1]) + kind[1:]
	writeJSON(w, http.StatusNotFound, map[string]string{
		"_tag": label + "NotFoundError", kind + "ID": id, "message": label + " not found: " + id,
	})
}
