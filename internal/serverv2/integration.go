package serverv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type integrationRoutes struct {
	config      *configRoutes
	sources     *wellKnownSources
	cwd         string
	provider    *v2provider.Resolver
	credentials *credentialRoutes
	plugins     *pluginRoutes
}

type integrationRegistry struct {
	entries map[string]v2provider.Integration
	workers []*pluginbridge.V2Plugin
}

type integrationConnection struct {
	Type   string  `json:"type"`
	ID     *string `json:"id,omitempty"`
	Label  *string `json:"label,omitempty"`
	Method string  `json:"method,omitempty"`
	Name   string  `json:"name,omitempty"`
}

type integrationInfo struct {
	v2provider.Integration
	Connections []integrationConnection `json:"connections"`
}

func projectIntegration(entry v2provider.Integration, saved []credential.Connection) integrationInfo {
	info := integrationInfo{Integration: entry, Connections: []integrationConnection{}}
	for _, item := range saved {
		info.Connections = append(info.Connections, integrationConnection{
			Type: "credential", ID: &item.ID, Label: &item.Label, Method: item.Method,
		})
	}
	for _, method := range entry.Methods {
		if method.Names == nil {
			continue
		}
		for _, name := range *method.Names {
			if os.Getenv(name) != "" {
				info.Connections = append(info.Connections, integrationConnection{Type: "env", Name: name})
			}
		}
	}
	return info
}

func (routes integrationRoutes) read(w http.ResponseWriter, r *http.Request, one bool) {
	requested, ok := catalogPathID(w, r, "integrationID")
	if !ok || !validLocationQuery(w, r) {
		return
	}
	location, directory, ok := catalogLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	documents, err := routes.config.v2Loader().Documents(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	registry, err := routes.registry(r.Context(), directory, documents)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	entry, found := registry.entries[requested]
	if one && !found {
		writeCatalogNotFound(w, "integration", requested)
		return
	}
	saved, err := routes.credentials.store.Connections(r.Context())
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if one {
		writeJSON(w, http.StatusOK, scopedCatalog{location, projectIntegration(entry, saved[requested])})
		return
	}
	permissions, err := loadPermissionConfig(documents)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	items := make([]integrationInfo, 0, len(registry.entries))
	for _, entry := range v2provider.OrderedIntegrations(registry.entries) {
		if permissionRuleEffect(permissions.policies, "integration.connect", entry.ID) != permissionDeny {
			items = append(items, projectIntegration(entry, saved[entry.ID]))
		}
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, items})
}

func (routes integrationRoutes) connect(kind, schema string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := catalogPathID(w, r, "integrationID")
		if !ok || !validLocationQuery(w, r) {
			return
		}
		var payload struct {
			Key      string         `json:"key"`
			MethodID string         `json:"methodID"`
			Label    *string        `json:"label"`
			Answer   map[string]any `json:"answer"`
		}
		if !decodeMutation(w, r, schema, &payload) {
			return
		}
		_, directory, ok := catalogLocation(w, r, routes.cwd)
		if !ok {
			return
		}
		entry, ok := routes.connectable(w, r, directory, id)
		if !ok {
			return
		}
		method := slices.IndexFunc(entry.Methods, func(method v2provider.IntegrationMethod) bool {
			return method.Type == kind && (kind == "key" || method.ID == payload.MethodID)
		})
		if method == -1 {
			if kind == "key" {
				writeUnexpected(w, r, fmt.Errorf("key method not found for integration %q", id))
			} else {
				writeIntegrationAuthorization(w, "External method not found: "+payload.MethodID)
			}
			return
		}
		if reason := integrationAnswerError(entry.Methods[method].Form, kind, payload.Answer); reason != "" {
			writeIntegrationAuthorization(w, reason)
			return
		}
		value := map[string]any{"type": kind}
		if kind == "key" {
			value["key"] = payload.Key
		} else {
			value["methodID"] = payload.MethodID
		}
		if len(payload.Answer) != 0 {
			value["metadata"] = payload.Answer
		}
		if err := routes.save(r.Context(), entry, value, payload.Label); err != nil {
			writeUnexpected(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (routes integrationRoutes) registry(ctx context.Context, directory string, documents []map[string]any) (integrationRegistry, error) {
	workers, err := routes.plugins.load(ctx, directory)
	if err != nil {
		return integrationRegistry{}, err
	}
	cfg := config.MergeDocuments(documents)
	entries := routes.provider.Integrations(ctx, cfg)
	routes.sources.integrations(entries)
	for _, worker := range workers {
		if !worker.EditsIntegrations() {
			continue
		}
		raw, err := worker.Call(ctx, "integration.apply", v2provider.OrderedIntegrations(entries))
		if err != nil {
			return integrationRegistry{}, err
		}
		var rows []v2provider.Integration
		if err := json.Unmarshal(raw, &rows); err != nil {
			return integrationRegistry{}, err
		}
		clear(entries)
		for _, row := range rows {
			entries[row.ID] = row
		}
	}
	v2provider.ConfigureIntegrations(entries, cfg)
	return integrationRegistry{entries, workers}, nil
}

func (routes integrationRoutes) connectCatalog(w http.ResponseWriter, r *http.Request, directory, id string) (integrationRegistry, bool) {
	documents, err := routes.config.v2Loader().Documents(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return integrationRegistry{}, false
	}
	permissions, err := loadPermissionConfig(documents)
	if err != nil {
		writeUnexpected(w, r, err)
		return integrationRegistry{}, false
	}
	if permissionRuleEffect(permissions.policies, "integration.connect", id) == permissionDeny {
		writeIntegrationPolicyDenied(w, id)
		return integrationRegistry{}, false
	}
	registry, err := routes.registry(r.Context(), directory, documents)
	if err != nil {
		writeUnexpected(w, r, err)
		return integrationRegistry{}, false
	}
	return registry, true
}

func (routes integrationRoutes) connectable(w http.ResponseWriter, r *http.Request, directory, id string) (v2provider.Integration, bool) {
	registry, ok := routes.connectCatalog(w, r, directory, id)
	if !ok {
		return v2provider.Integration{}, false
	}
	entry, found := registry.entries[id]
	if !found {
		writeCatalogNotFound(w, "integration", id)
	}
	return entry, found
}

func (routes integrationRoutes) exists(w http.ResponseWriter, r *http.Request, directory, id string) bool {
	documents, err := routes.config.v2Loader().Documents(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return false
	}
	registry, err := routes.registry(r.Context(), directory, documents)
	if err != nil {
		writeUnexpected(w, r, err)
		return false
	}
	if _, found := registry.entries[id]; !found {
		writeCatalogNotFound(w, "integration", id)
		return false
	}
	return true
}

func (routes integrationRoutes) save(ctx context.Context, integration v2provider.Integration, value any, label *string) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	routes.credentials.mu.Lock()
	defer routes.credentials.mu.Unlock()
	entry := credential.Entry{ID: credential.NewID(), IntegrationID: integration.ID, Value: data}
	if label == nil {
		saved, err := routes.credentials.store.Connections(ctx)
		if err != nil {
			return err
		}
		entry.Label = availableConnectionLabel(integration.Name, saved[integration.ID])
	} else {
		entry.Label = *label
	}
	_, change, err := routes.credentials.store.Create(ctx, entry, true)
	if err == nil {
		routes.credentials.publish(change)
	}
	return err
}

func availableConnectionLabel(name string, connections []credential.Connection) string {
	used := make(map[string]bool, len(connections))
	for _, item := range connections {
		used[item.Label] = true
	}
	label := name
	for suffix := 2; used[label]; suffix++ {
		label = fmt.Sprintf("%s %d", name, suffix)
	}
	return label
}

func integrationAnswerError(raw json.RawMessage, kind string, answer map[string]any) string {
	if len(raw) == 0 {
		if len(answer) != 0 && kind != "oauth" {
			if kind == "key" {
				return "Key method does not accept a form answer"
			}
			return "External method does not accept a form answer"
		}
		return ""
	}
	var fields []formField
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "Invalid connection form"
	}
	if reason := validateFormFields(fields); reason != "" {
		return reason
	}
	return validateFormAnswer(fields, answer)
}

func writeIntegrationPolicyDenied(w http.ResponseWriter, integrationID string) {
	writeJSON(w, http.StatusBadRequest, invalidRequestError{
		apiError: apiError{Tag: "InvalidRequestError",
			Message: "Blocked by configuration policy: connecting " + integrationID + " is not allowed"},
		Kind: "integration_policy",
	})
}

func writeIntegrationAuthorization(w http.ResponseWriter, reason string) {
	writeJSON(w, http.StatusBadRequest, invalidRequestError{
		apiError: apiError{Tag: "InvalidRequestError", Message: reason},
		Kind:     "integration_authorization",
	})
}
