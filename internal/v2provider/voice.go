package v2provider

import (
	"cmp"
	"maps"
	"slices"
)

// VoiceModel identifies a realtime model from the pinned provider catalog.
type VoiceModel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	API         string `json:"api"`
	ReleaseDate string `json:"releaseDate"`
	BaseURL     string `json:"baseURL"`
	WireID      string `json:"-"`
}

// VoiceModels lists catalog models that speak the engine's API, in release
// order. An unconnected provider lists the pinned models without local overrides.
func VoiceModels(cfg map[string]any, provider, api string, connected bool) []VoiceModel {
	pinned := mediaCatalog()[provider].Voices
	models := make([]VoiceModel, 0, len(pinned))
	if connected && !providerEnabled(cfg, provider) {
		return models
	}
	configured := object(providerConfigs(cfg)[provider])
	overrides := object(configured["models"])
	byID := make(map[string]VoiceModel, len(pinned))
	for _, model := range pinned {
		if model.API == api {
			byID[model.ID] = model
		}
	}
	add := func(id string, override map[string]any) {
		wire := firstNonempty(text(override["modelID"]), id)
		model, known := byID[wire]
		if !known || boolean(override["disabled"]) ||
			(firstNonempty(text(override["type"]), "realtime") != "realtime") {
			return
		}
		model.ID, model.WireID = id, wire
		model.Name = firstNonempty(text(override["name"]), model.Name)
		model.BaseURL = firstNonempty(text(object(override["settings"])["baseURL"]), configuredBaseURL(configured), model.BaseURL)
		models = append(models, model)
	}
	for _, model := range pinned {
		if model.API != api {
			continue
		}
		if connected {
			add(model.ID, object(overrides[model.ID]))
		} else {
			models = append(models, model)
		}
	}
	if connected {
		for _, id := range slices.Sorted(maps.Keys(overrides)) {
			if _, known := byID[id]; !known {
				add(id, object(overrides[id]))
			}
		}
	}
	slices.SortStableFunc(models, func(a, b VoiceModel) int { return cmp.Compare(b.ReleaseDate, a.ReleaseDate) })
	return models
}
