package v2provider

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/credential"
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
func (r *Resolver) Inventory(ctx context.Context, cfg map[string]any) (Inventory, error) {
	return r.inventory(ctx, cfg, "")
}

func (r *Resolver) inventory(ctx context.Context, cfg map[string]any, mediaKind string) (Inventory, error) {
	configured := providerConfigs(cfg)
	metadata := r.loadCatalog(ctx)
	credentials, err := r.connectedCredentials(ctx)
	if err != nil {
		return Inventory{}, err
	}
	codex, err := r.codexConnection(ctx)
	if err != nil {
		return Inventory{}, err
	}
	ids := map[string]struct{}{}
	for id := range metadata {
		ids[id] = struct{}{}
	}
	for id := range configured {
		ids[id] = struct{}{}
	}
	for id := range mediaCatalog() {
		ids[id] = struct{}{}
	}
	result := Inventory{Providers: []map[string]any{}, Models: []map[string]any{}}
	var preferred modelRef
	if mediaKind == "" {
		preferred = parseModel(cfg["model"])
		if preferred.provider == "" {
			preferred = defaultConfiguredModel(configured, cfg, codex != nil)
		}
		if preferred.provider == "" {
			preferred = defaultCatalogModel(metadata, credentials, configured, cfg, codex != nil)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		usingCodex := id == "openai" && codex != nil
		entry := object(configured[id])
		canonical := firstNonempty(text(entry["canonical"]), id)
		provider, _ := providerCatalogMetadata(canonical, metadata)
		if !providerEnabled(cfg, id) ||
			!providerConnected(id, provider, entry, credentials) {
			continue
		}
		row := providerDefinition(id, configured, metadata, codex, nil)
		pkg := firstNonempty(text(row["package"]), "@opencode/ai/providers/openai-compatible")
		settings := object(row["settings"])
		result.Providers = append(result.Providers, row)

		models := object(entry["models"])
		available := provider.Models
		if usingCodex {
			available = codexModels().models
		}
		mediaModels := mediaCatalog()[canonical].Models
		capacity := len(models)
		if mediaKind == "" {
			capacity += len(available)
		}
		modelIDs := make(map[string]struct{}, capacity)
		if mediaKind == "" {
			for id := range available {
				modelIDs[id] = struct{}{}
			}
		}
		for id := range models {
			modelIDs[id] = struct{}{}
		}
		for id, pinned := range mediaModels {
			if mediaKind == "" || pinned.Type == mediaKind {
				modelIDs[id] = struct{}{}
			}
		}
		for _, modelID := range slices.Sorted(maps.Keys(modelIDs)) {
			modelEntry := object(models[modelID])
			if boolean(modelEntry["disabled"]) || (usingCodex && !codexAllows(modelID, modelEntry)) {
				continue
			}
			if usingCodex {
				modelEntry = codexModelEntry(modelID, modelEntry)
			}
			modelMeta := available[modelID]
			if modelMeta.ID == "" {
				modelMeta = available[firstNonempty(text(modelEntry["modelID"]), text(modelEntry["id"]))]
			}
			if pinned, ok := mediaModels[modelID]; ok && text(modelEntry["type"]) == "" {
				mediaEntry := map[string]any{"type": pinned.Type, "package": pinned.Package}
				maps.Copy(mediaEntry, modelEntry)
				modelEntry, modelMeta = mediaEntry, pinned.Model
			}
			if mediaKind != "" && text(modelEntry["type"]) != mediaKind {
				continue
			}
			model := inventoryModel(id, pkg, modelID, modelMeta, settings, modelEntry, usingCodex)
			if usingCodex {
				model["headers"] = mergeProviderHeaders(object(row["headers"]), object(model["headers"]))
			}
			result.Models = append(result.Models, model)
			if id == preferred.provider && modelID == preferred.model && (model["type"] == nil || model["type"] == "chat") {
				result.Default = model
			}
		}
	}
	slices.SortStableFunc(result.Models, func(a, b map[string]any) int {
		return cmp.Compare(b["time"].(map[string]int64)["released"], a["time"].(map[string]int64)["released"])
	})
	return result, nil
}

// Provider returns the definition by ID even if it requires activation.
func (r *Resolver) Provider(ctx context.Context, cfg map[string]any, id string) (map[string]any, error) {
	configured := providerConfigs(cfg)
	var codex *credential.OAuthConnection
	if id == "openai" || text(object(configured[id])["canonical"]) != "" {
		var err error
		codex, err = r.codexConnection(ctx)
		if err != nil {
			return nil, err
		}
	}
	return providerDefinition(id, configured, r.loadCatalog(ctx), codex, nil), nil
}

func providerCatalogMetadata(id string, metadata catalog.Catalog) (catalog.Provider, bool) {
	if provider, known := metadata[id]; known {
		return provider, true
	}
	pinned, known := mediaCatalog()[id]
	return catalog.Provider{ID: id, Name: pinned.Name, Env: pinned.Env}, known
}

func providerDefinition(id string, configured map[string]any, metadata catalog.Catalog, codex *credential.OAuthConnection, seen map[string]bool) map[string]any {
	if seen[id] {
		return nil
	}
	entry := object(configured[id])
	meta, known := providerCatalogMetadata(id, metadata)
	row := builtinProviderDefinition(id)
	if row == nil {
		if !known && entry == nil {
			return nil
		}
		row = map[string]any{"id": id, "name": firstNonempty(meta.Name, id), "activation": "auto", "package": meta.NPM}
		if len(meta.Env) != 0 {
			row["integrationID"] = id
		}
		if meta.API != "" {
			row["settings"] = map[string]any{"baseURL": meta.API}
		}
	}
	if id == "openai" && codex != nil {
		headers := make(map[string]any)
		for key, value := range codexHeaders(codex) {
			headers[key] = value
		}
		row["headers"] = headers
		settings := object(row["settings"])
		settings["baseURL"] = codexBaseURL
	}
	if entry == nil {
		return row
	}
	if canonical := text(entry["canonical"]); canonical != "" {
		if seen == nil {
			seen = make(map[string]bool)
		}
		seen[id] = true
		if base := providerDefinition(canonical, configured, metadata, codex, seen); base != nil {
			// Canonical definitions supply transport settings. The alias owns
			// its public identity and may select its own integration.
			for _, field := range []string{"name", "package", "settings", "headers", "body", "compatibility"} {
				if value, ok := base[field]; ok {
					row[field] = value
				}
			}
		}
	}
	row["activation"] = "enabled"
	copyCatalogFields(row, entry, "canonical", "integrationID", "activation", "compatibility")
	if name := text(entry["name"]); name != "" {
		row["name"] = name
	}
	if pkg := firstNonempty(text(entry["package"]), text(entry["npm"])); pkg != "" {
		row["package"] = nativeProviderPackage(pkg)
	}
	settings := object(row["settings"])
	if api := text(entry["api"]); api != "" {
		settings = mergeProviderObject(settings, map[string]any{"baseURL": api})
	}
	settings = mergeProviderObject(mergeProviderObject(settings, object(entry["options"])), object(entry["settings"]))
	if settings != nil {
		row["settings"] = settings
	}
	if body := mergeProviderObject(object(row["body"]), object(entry["body"])); body != nil {
		row["body"] = body
	}
	if headers := mergeProviderHeaders(object(row["headers"]), object(entry["headers"])); headers != nil {
		row["headers"] = headers
	}
	return row
}

func mergeProviderHeaders(base, overlay map[string]any) map[string]any {
	if overlay == nil {
		return base
	}
	headers := maps.Clone(base)
	if headers == nil {
		headers = make(map[string]any, len(overlay))
	}
	for _, key := range slices.Sorted(maps.Keys(overlay)) {
		for original := range headers {
			if strings.EqualFold(original, key) {
				delete(headers, original)
			}
		}
		headers[key] = overlay[key]
	}
	return headers
}

func mergeProviderObject(base, overlay map[string]any) map[string]any {
	if overlay == nil {
		return base
	}
	merged := make(map[string]any, len(base)+len(overlay))
	maps.Copy(merged, base)
	for key, value := range overlay {
		left, right := object(base[key]), object(value)
		if left != nil && right != nil {
			value = mergeProviderObject(left, right)
		}
		merged[key] = value
	}
	return merged
}

func nativeProviderPackage(pkg string) string {
	if pkg == "@ai-sdk/openai-compatible" {
		return "@opencode/ai/providers/openai-compatible"
	}
	return pkg
}

func builtinProviderDefinition(id string) map[string]any {
	var name, pkg, baseURL string
	switch id {
	case "anthropic":
		name, pkg, baseURL = "Anthropic", "anthropic", builtinBaseURL(id)+"/v1"
	case "openai":
		name, pkg, baseURL = "OpenAI", "openai/responses", builtinBaseURL(id)
	case "opencode":
		name, pkg, baseURL = "OpenCode", "openai-compatible", "https://opencode.ai/inference/openai/v1"
	case "ollama":
		name, pkg, baseURL = "Ollama", "openai-compatible", "http://127.0.0.1:11434/v1"
	default:
		return nil
	}
	settings := map[string]any{"baseURL": baseURL}
	row := map[string]any{"id": id, "integrationID": id, "name": name, "activation": "auto",
		"package": "@opencode/ai/providers/" + pkg, "settings": settings}
	switch id {
	case "openai":
		settings["transport"] = "websocket"
	case "opencode":
		row["activation"] = "enabled"
		settings["apiKey"] = "public"
	case "ollama":
		row["activation"] = "enabled"
		delete(row, "integrationID")
		settings["apiKey"], settings["provider"] = "", "ollama"
	}
	return row
}

func providerConnected(id string, provider catalog.Provider, entry map[string]any, credentials map[string]bool) bool {
	return entry != nil || firstEnv(provider.Env) != "" || credentials[providerIntegrationID(id, entry)]
}

func inventoryModel(providerID, pkg, alias string, model catalog.Model, settings, entry map[string]any, usingCodex bool) map[string]any {
	modelID := firstNonempty(text(entry["modelID"]), text(entry["id"]), alias)
	if usingCodex {
		if pinned, ok := codexModels().models[alias]; ok {
			model = pinned
		}
		model = codexLimit(model, modelID)
		model.Cost = nil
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
