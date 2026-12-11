package v2provider

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/rotemmiz/opcode42/internal/credstore"
	"github.com/rotemmiz/opcode42/internal/engine/catalog"
)

// Inventory describes the providers and models the current location can use.
// The rows use the V2 wire fields and never read secrets out of the credential store.
type Inventory struct {
	Providers []map[string]any
	Models    []map[string]any
	Default   map[string]any
}

// Inventory builds the catalog from the same configuration used for prompts.
func (r *Resolver) Inventory(ctx context.Context, cfg map[string]any) Inventory {
	configured := providerConfigs(cfg)
	metadata := r.loadCatalog(ctx)
	credentials := credstore.Load()
	ids := map[string]struct{}{}
	for id := range metadata {
		ids[id] = struct{}{}
	}
	for id := range configured {
		ids[id] = struct{}{}
	}
	result := Inventory{Providers: []map[string]any{}, Models: []map[string]any{}}
	preferred := parseModel(cfg["model"])
	if preferred.provider == "" {
		preferred = defaultConfiguredModel(configured, cfg)
	}
	if preferred.provider == "" {
		preferred = defaultCatalogModel(metadata, credentials, configured, cfg)
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		entry := object(configured[id])
		canonical := text(entry["canonical"])
		provider := metadata[firstNonempty(canonical, id)]
		if !providerEnabled(cfg, id) ||
			!providerConnected(id, provider, entry, credentials) {
			continue
		}
		pkg := firstNonempty(text(entry["package"]), text(entry["npm"]), provider.NPM, "@opencode/ai/providers/openai-compatible")
		settings := make(map[string]any)
		maps.Copy(settings, object(entry["options"]))
		maps.Copy(settings, object(entry["settings"]))
		row := map[string]any{"id": id, "name": firstNonempty(text(entry["name"]), provider.Name, id),
			"package": pkg, "activation": "enabled"}
		copyCatalogFields(row, entry, "canonical", "integrationID", "activation", "compatibility", "headers", "body")
		if len(settings) != 0 {
			row["settings"] = settings
		}
		result.Providers = append(result.Providers, row)

		models := object(entry["models"])
		modelIDs := make(map[string]struct{}, len(provider.Models)+len(models))
		for id := range provider.Models {
			modelIDs[id] = struct{}{}
		}
		for id := range models {
			modelIDs[id] = struct{}{}
		}
		for _, modelID := range slices.Sorted(maps.Keys(modelIDs)) {
			modelEntry := object(models[modelID])
			if boolean(modelEntry["disabled"]) {
				continue
			}
			model := inventoryModel(id, pkg, modelID, provider, settings, modelEntry)
			result.Models = append(result.Models, model)
			if id == preferred.provider && modelID == preferred.model {
				result.Default = model
			}
		}
	}
	slices.SortStableFunc(result.Models, func(a, b map[string]any) int {
		return cmp.Compare(b["time"].(map[string]int64)["released"], a["time"].(map[string]int64)["released"])
	})
	return result
}

func providerConnected(id string, provider catalog.Provider, entry map[string]any, credentials map[string]credstore.Record) bool {
	return entry != nil || firstEnv(provider.Env) != "" || credentials[id] != nil
}

func inventoryModel(providerID, pkg, alias string, provider catalog.Provider, settings, entry map[string]any) map[string]any {
	modelID := firstNonempty(text(entry["modelID"]), text(entry["id"]), alias)
	model, ok := provider.Models[alias]
	if !ok {
		model = provider.Models[modelID]
	}
	model = withModelConfig(model, alias, entry)
	input, output := []string{"text"}, []string{"text"}
	if model.Modalities != nil {
		if model.Modalities.Input != nil {
			input = model.Modalities.Input
		}
		if model.Modalities.Output != nil {
			output = model.Modalities.Output
		}
	}
	capabilities := map[string]any{"tools": model.ToolCall, "input": input, "output": output}
	if model.Temperature || object(entry["capabilities"])["temperature"] != nil {
		capabilities["temperature"] = model.Temperature
	}
	copyCatalogFields(capabilities, object(entry["capabilities"]), "freeform")
	released := int64(0)
	releaseDate := firstNonempty(text(entry["releaseDate"]), text(entry["release_date"]), model.ReleaseDate)
	if len(releaseDate) == len("2006-01") {
		releaseDate += "-01"
	}
	if date, err := time.Parse(time.DateOnly, releaseDate); err == nil {
		released = date.UnixMilli()
	}
	if value, ok := object(entry["time"])["released"].(float64); ok {
		released = int64(value)
	}
	cost := []map[string]any{}
	if model.Cost != nil {
		cost = append(cost, map[string]any{"input": model.Cost.Input, "output": model.Cost.Output,
			"cache": map[string]float64{"read": model.Cost.CacheRead, "write": model.Cost.CacheWrite}})
	}
	row := map[string]any{"id": alias, "modelID": modelID, "providerID": providerID, "name": model.Name,
		"package": pkg, "capabilities": capabilities, "cost": cost, "time": map[string]int64{"released": released},
		"status": firstNonempty(model.Status, "active"), "enabled": true, "limit": model.Limit, "variants": inventoryVariants(entry["variants"])}
	if model.Family != "" {
		row["family"] = model.Family
	}
	modelSettings := maps.Clone(settings)
	maps.Copy(modelSettings, object(entry["settings"]))
	if len(modelSettings) != 0 {
		row["settings"] = modelSettings
	}
	copyCatalogFields(row, entry, "canonical", "type", "family", "package", "compatibility", "headers", "body", "status", "experimental", "enabled")
	if configured, ok := entry["cost"].([]any); ok {
		row["cost"] = configured
	}
	return row
}

func inventoryVariants(raw any) []map[string]any {
	variants := []map[string]any{}
	for _, value := range list(raw) {
		if variant := object(value); text(variant["id"]) != "" {
			variants = append(variants, variant)
		}
	}
	entries := object(raw)
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		variant := map[string]any{"id": id}
		copyCatalogFields(variant, object(entries[id]), "settings", "headers", "body")
		variants = append(variants, variant)
	}
	return variants
}

func copyCatalogFields(dst, src map[string]any, keys ...string) {
	for _, key := range keys {
		if value, ok := src[key]; ok {
			dst[key] = value
		}
	}
}
