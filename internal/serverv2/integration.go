package serverv2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type integrationRoutes struct {
	cwd         string
	provider    *v2provider.Resolver
	credentials *credentialRoutes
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
	documents, err := config.LoadV2Documents(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	entries := routes.provider.Integrations(r.Context(), config.MergeDocuments(documents))
	entry, found := entries[requested]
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
	items := make([]integrationInfo, 0, len(entries))
	for _, entry := range v2provider.OrderedIntegrations(entries) {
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
		documents, err := config.LoadV2Documents(directory)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		permissions, err := loadPermissionConfig(documents)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		if permissionRuleEffect(permissions.policies, "integration.connect", id) == permissionDeny {
			writeIntegrationPolicyDenied(w, id)
			return
		}
		entry, found := routes.provider.Integrations(r.Context(), config.MergeDocuments(documents))[id]
		if !found {
			writeCatalogNotFound(w, "integration", id)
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
		routes.save(w, r, entry, value, payload.Label)
	}
}

func (routes integrationRoutes) save(w http.ResponseWriter, r *http.Request, integration v2provider.Integration,
	value map[string]any, label *string,
) {
	data, err := json.Marshal(value)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	ctx := r.Context()
	routes.credentials.mu.Lock()
	defer routes.credentials.mu.Unlock()
	entry := credential.Entry{ID: credential.NewID(), IntegrationID: integration.ID, Value: data}
	if label == nil {
		saved, err := routes.credentials.store.Connections(ctx)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		entry.Label = availableConnectionLabel(integration.Name, saved[integration.ID])
	} else {
		entry.Label = *label
	}
	_, change, err := routes.credentials.store.Create(ctx, entry, true)
	routes.credentials.finish(w, r, change, err)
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
		if len(answer) != 0 {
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
