package v2provider

import (
	"context"
	_ "embed"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"sync"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// Integration is a provider's public connection definition.
type Integration struct {
	ID       string              `json:"id"`
	Name     string              `json:"name"`
	Metadata map[string]any      `json:"metadata,omitempty"`
	Methods  []IntegrationMethod `json:"methods"`
}

// IntegrationMethod describes a connection method without any stored credentials.
type IntegrationMethod struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"`
	Label   string          `json:"label,omitempty"`
	Names   *[]string       `json:"names,omitempty"`
	Form    json.RawMessage `json:"form,omitempty"`
	Command *[]string       `json:"command,omitempty"`
}

//go:embed integration_catalog.json
var integrationCatalogJSON []byte

var bundledIntegrations = sync.OnceValue(func() map[string]Integration {
	var rows []Integration
	if err := json.Unmarshal(integrationCatalogJSON, &rows); err != nil {
		panic(err)
	}
	result := make(map[string]Integration, len(rows))
	for _, row := range rows {
		result[row.ID] = row
	}
	return result
})

// Integrations combines the pinned registry with models.dev providers and the location's provider config.
func (r *Resolver) Integrations(ctx context.Context, cfg map[string]any) map[string]Integration {
	integrations := maps.Clone(bundledIntegrations())
	if os.Getenv("OPENCODE_DISABLE_MODELS_FETCH") == "" {
		for id, provider := range r.loadCatalog(ctx) {
			if _, known := integrations[id]; known || len(provider.Env) == 0 {
				continue
			}
			integrations[id] = Integration{ID: id, Name: firstNonempty(provider.Name, id),
				Methods: []IntegrationMethod{{Type: "key"}, {Type: "env", Names: &provider.Env}}}
		}
	}
	for id, value := range providerConfigs(cfg) {
		entry := object(value)
		integration, known := integrations[id]
		if !known {
			integration = Integration{ID: id, Name: id, Methods: []IntegrationMethod{{Type: "key", Label: "Manually enter API Key"}}}
		}
		integration.Name = firstNonempty(text(entry["name"]), integration.Name)
		if raw, defined := entry["env"].([]any); defined {
			names := make([]string, 0, len(raw))
			names = append(names, stringList(raw)...)
			integration.Methods = slices.Clone(integration.Methods)
			index := slices.IndexFunc(integration.Methods, func(method IntegrationMethod) bool { return method.Type == "env" })
			method := IntegrationMethod{Type: "env", Names: &names}
			if index == -1 {
				integration.Methods = append(integration.Methods, method)
			} else {
				integration.Methods[index] = method
			}
		}
		integrations[id] = integration
	}
	return integrations
}

// OrderedIntegrations puts the registry in display name order.
func OrderedIntegrations(integrations map[string]Integration) []Integration {
	result := slices.Collect(maps.Values(integrations))
	order := collate.New(language.English)
	slices.SortFunc(result, func(a, b Integration) int {
		if cmp := order.CompareString(a.Name, b.Name); cmp != 0 {
			return cmp
		}
		return order.CompareString(a.ID, b.ID)
	})
	return result
}

func integrationEnvironment(id string, entry map[string]any, fallback []string) []string {
	if raw, defined := entry["env"].([]any); defined {
		return stringList(raw)
	}
	for _, method := range bundledIntegrations()[id].Methods {
		if method.Names != nil {
			return *method.Names
		}
	}
	return fallback
}
