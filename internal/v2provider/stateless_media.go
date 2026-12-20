package v2provider

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/session"
)

//go:embed media_catalog.json
var mediaCatalogJSON []byte

type mediaCatalogModel struct {
	catalog.Model
	Type       string `json:"type"`
	Package    string `json:"package"`
	BaseURL    string `json:"baseURL"`
	MediaInput string `json:"mediaInput"`
}

type mediaCatalogProvider struct {
	Voices []VoiceModel                 `json:"voices"`
	Name   string                       `json:"name"`
	Env    []string                     `json:"env"`
	Models map[string]mediaCatalogModel `json:"models"`
}

var mediaCatalog = sync.OnceValue(func() map[string]mediaCatalogProvider {
	var providers map[string]mediaCatalogProvider
	if err := json.Unmarshal(mediaCatalogJSON, &providers); err != nil {
		panic(err)
	}
	return providers
})

// GenerationConfigurationError identifies invalid provider configuration.
type GenerationConfigurationError string

func (err GenerationConfigurationError) Error() string { return string(err) }

type resolvedMediaModel struct {
	Ref        session.V2ModelRef
	Type       string
	Canonical  string
	Package    string
	WireID     string
	BaseURL    string
	MediaInput string
	Env        []string
	Settings   map[string]any
	Headers    map[string]string
	Body       map[string]any
	provider   map[string]any
	directory  string
}

func (selected resolvedMediaModel) unsupported() GenerationModelError {
	return GenerationModelError{Ref: selected.Ref, Capability: selected.Type, Package: firstNonempty(selected.Package, "unknown")}
}

func (r *Resolver) sessionMediaModels(ctx context.Context, directory, kind string) (Inventory, modelRef, error) {
	cfg, err := r.config.Load(directory)
	if err != nil {
		return Inventory{}, modelRef{}, err
	}
	setting := object(cfg["experimental"])[kind+"_generate"]
	if setting == false {
		return Inventory{}, modelRef{}, nil
	}
	inventory, err := r.inventory(ctx, cfg, kind)
	return inventory, parseModel(object(setting)["model"]), err
}

func (r *Resolver) resolveMediaModel(ctx context.Context, model session.V2ModelRef, capability, directory string) (resolvedMediaModel, error) {
	cfg, err := r.config.Load(directory)
	if err != nil {
		return resolvedMediaModel{}, err
	}
	missing := GenerationModelError{Ref: model, Capability: capability}
	if model.ProviderID == "" || model.ID == "" || !providerEnabled(cfg, model.ProviderID) {
		return resolvedMediaModel{}, missing
	}
	provider := object(providerConfigs(cfg)[model.ProviderID])
	entry := object(object(provider["models"])[model.ID])
	canonical := firstNonempty(text(provider["canonical"]), model.ProviderID)
	bundled := mediaCatalog()[canonical]
	pinned := bundled.Models[model.ID]
	if boolean(entry["disabled"]) {
		return resolvedMediaModel{}, missing
	}
	kind := firstNonempty(text(entry["type"]), pinned.Type)
	if kind == "" {
		_, known := r.loadCatalog(ctx).Lookup(canonical, model.ID)
		if known || entry != nil {
			kind = "chat"
		}
	}
	if kind != capability {
		switch kind {
		case "chat", "image", "video", "decision":
			missing.Type = kind
		}
		return resolvedMediaModel{}, missing
	}
	var variant map[string]any
	if model.Variant != nil && *model.Variant != "default" {
		variant = findVariant(entry["variants"], *model.Variant)
		if variant == nil {
			return resolvedMediaModel{}, ModelRouteError(fmt.Sprintf("Variant unavailable for %s/%s: %s", model.ProviderID, model.ID, *model.Variant))
		}
	}
	settings, headers, body := map[string]any{}, map[string]string{}, map[string]any{}
	for _, scope := range []map[string]any{provider, entry, variant} {
		local := object(scope["settings"])
		maps.Copy(settings, local)
		maps.Copy(body, object(scope["body"]))
		addModelHeaders(headers, object(local["headers"]))
		addModelHeaders(headers, object(scope["headers"]))
	}
	return resolvedMediaModel{
		Ref: model, Type: capability, Canonical: canonical, Env: bundled.Env, provider: provider,
		Package: firstNonempty(text(entry["package"]), pinned.Package, text(provider["package"])),
		WireID:  firstNonempty(text(entry["modelID"]), model.ID),
		BaseURL: firstNonempty(os.Getenv("OPCODE_PROVIDER_BASE_URL"), text(settings["baseURL"]), configuredBaseURL(provider), pinned.BaseURL),
		MediaInput: firstNonempty(text(object(entry["compatibility"])["mediaInput"]),
			text(object(provider["compatibility"])["mediaInput"]), pinned.MediaInput),
		Settings: settings, Headers: headers, Body: body, directory: directory,
	}, nil
}

func (r *Resolver) mediaCredential(ctx context.Context, selected resolvedMediaModel) (requestAuth, error) {
	credentialConfig := make(map[string]any, len(selected.provider)+1)
	maps.Copy(credentialConfig, selected.provider)
	credentialConfig["settings"] = selected.Settings
	return r.requestCredential(ctx, firstNonempty(selected.directory, config.GlobalConfigDir()), selected.Ref.ProviderID, selected.Canonical,
		catalog.Provider{Env: selected.Env}, credentialConfig)
}

func generationBaseURL(model session.V2ModelRef, baseURL string) (string, error) {
	var missingVars []string
	baseURL = os.Expand(baseURL, func(name string) string {
		value, ok := os.LookupEnv(name)
		if !ok {
			missingVars = append(missingVars, name)
		}
		return value
	})
	if len(missingVars) > 0 {
		verb := "are"
		if len(missingVars) == 1 {
			verb = "is"
		}
		return "", GenerationConfigurationError(fmt.Sprintf("Cannot initialize %s/%s: %s %s required to resolve the provider endpoint",
			model.ProviderID, model.ID, strings.Join(missingVars, ", "), verb))
	}
	if !ValidBaseURL(baseURL) {
		return "", GenerationConfigurationError(fmt.Sprintf("Cannot initialize %s/%s: invalid provider base URL", model.ProviderID, model.ID))
	}
	return baseURL, nil
}

func mediaNativeOptions(settings map[string]any) map[string]any {
	options := maps.Clone(settings)
	for _, key := range []string{
		"apiKey", "accessToken", "authToken", "baseURL", "headers", "body", "encoding", "tls", "timeout", "headerTimeout",
		"chunkTimeout", "queryParams", "organization", "project", "location", "region", "workspaceID", "accountId",
		"apiVersion", "resourceName", "useDeploymentBasedUrls", "provider", "providerOptions", "native",
		"cache", "compaction", "transport",
	} {
		delete(options, key)
	}
	maps.Copy(options, object(settings["providerOptions"]))
	maps.Copy(options, object(settings["native"]))
	return options
}
