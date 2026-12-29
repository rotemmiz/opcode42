// Package v2provider resolves a native prompt's agent, model, and streaming
// client using the configuration of its location.
package v2provider

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/credresolve"
	"github.com/rotemmiz/opcode42/internal/resource"
	"github.com/rotemmiz/opcode42/internal/session"
)

// Resolver selects and configures the provider for a session location.
type Resolver struct {
	config       config.V2Loader
	catalog      catalog.Source
	oauth        credresolve.Accessor
	credentials  *credential.Store
	refreshOAuth OAuthRefresh
}

// New uses the supplied source for providers that need catalog metadata. A nil
// source uses the bundled catalog.
func New(source catalog.Source, oauth credresolve.Accessor) *Resolver {
	return &Resolver{catalog: source, oauth: oauth}
}

// WithCredentials connects the native store before the resolver serves requests.
func (r *Resolver) WithCredentials(store *credential.Store) *Resolver {
	r.credentials = store
	return r
}

// WithConfigLoader supplies the daemon's V2 configuration before serving requests.
func (r *Resolver) WithConfigLoader(loader config.V2Loader) *Resolver {
	r.config = loader
	return r
}

// Selection holds the resolved model, agent, request settings, and streaming adapter.
type Selection struct {
	Agent, ProviderID, ModelID, Variant string
	// WireModelID is the provider-facing name when the model has a local alias.
	WireModelID      string
	BaseURL          string
	Provider         llm.Provider
	Model            catalog.Model
	SystemPrompts    []string
	Temperature      *float64
	TopP             *float64
	Compaction       map[string]any
	NativeCompaction bool
	CacheTTL         string
	RequestScoped    bool
	Codex            bool
	WebSocket        bool
}

// ModelResolveHook may replace the catalog model or variant for one request.
type ModelResolveHook func(agent string, model session.V2ModelRef) (session.V2ModelRef, error)

// ModelRouteError reports a model or variant unavailable to a request hook.
type ModelRouteError string

func (err ModelRouteError) Error() string { return string(err) }

// UnsupportedCompactionError reports a native policy for a non-native route.
type UnsupportedCompactionError struct{ ProviderID, ModelID, Route string }

func (err UnsupportedCompactionError) Error() string {
	return fmt.Sprintf("Provider compaction is not supported by %s/%s (%s)", err.ProviderID, err.ModelID, err.Route)
}

// Resolve prefers an explicitly chosen model, then the agent's model, then
// the location's configured model or an available provider's default model.
func (r *Resolver) Resolve(ctx context.Context, directory, chosenAgent, providerID, modelID, variant string) (Selection, error) {
	return r.ResolveWithModelHook(ctx, directory, chosenAgent, providerID, modelID, variant, nil)
}

// ResolveWithModelHook applies the hook before configuring the provider client.
func (r *Resolver) ResolveWithModelHook(ctx context.Context, directory, chosenAgent, providerID, modelID, variant string,
	hook ModelResolveHook) (Selection, error) {
	cfg, err := r.config.Load(directory)
	if err != nil {
		return Selection{}, err
	}
	return r.resolve(ctx, directory, cfg, chosenAgent, modelRef{providerID, modelID, variant}, hook, false)
}

func (r *Resolver) resolve(ctx context.Context, directory string, cfg map[string]any, chosenAgent string, ref modelRef,
	hook ModelResolveHook, stateless bool,
) (Selection, error) {
	var agent resource.Agent
	var agentConfig map[string]any
	var err error
	if !stateless {
		agent, agentConfig, err = SelectAgent(directory, chosenAgent, cfg)
		if err != nil {
			return Selection{}, err
		}
	}
	if (ref.provider == "") != (ref.model == "") {
		return Selection{}, fmt.Errorf("both provider ID and model ID are required")
	}
	variant := ref.variant
	if ref.provider == "" {
		ref = agentModel(agent, agentConfig)
		if ref.provider == "" {
			ref = parseModel(cfg["model"])
		}
		if variant != "" {
			ref.variant = variant
		}
	}

	providers := providerConfigs(cfg)
	var codex *credential.OAuthConnection
	if ref.provider == "" || ref.provider == "openai" {
		codex, err = r.codexConnection(ctx)
		if err != nil {
			return Selection{}, err
		}
	}
	var cat catalog.Catalog
	if ref.provider == "" {
		ref = defaultConfiguredModel(providers, cfg, codex != nil)
		ref.variant = variant
	}
	entry := object(providers[ref.provider])
	modelConfig := object(object(entry["models"])[ref.model])
	if ref.provider == "" || modelConfig == nil || configuredBaseURL(entry) == "" || text(entry["canonical"]) != "" {
		cat = r.loadCatalog(ctx)
	}
	if ref.provider == "" {
		active, err := r.connectedCredentials(ctx)
		if err != nil {
			return Selection{}, err
		}
		ref = defaultCatalogModel(cat, active, providers, cfg, codex != nil)
		ref.variant = variant
		entry = object(providers[ref.provider])
		modelConfig = object(object(entry["models"])[ref.model])
	}
	if ref.provider == "" {
		return Selection{}, fmt.Errorf("no model configured for this location")
	}
	if !providerEnabled(cfg, ref.provider) {
		if stateless {
			return Selection{}, GenerationModelError{Ref: ref.sessionRef(), Capability: "chat"}
		}
		return Selection{}, fmt.Errorf("provider %q is disabled", ref.provider)
	}
	if !stateless && boolean(modelConfig["disabled"]) {
		return Selection{}, fmt.Errorf("model %q is disabled for provider %q", ref.model, ref.provider)
	}

	canonical := firstNonempty(text(entry["canonical"]), ref.provider)
	providerMeta := cat[canonical]
	catalogProvider := providerMeta
	usingCodex := ref.provider == "openai" && codex != nil
	if usingCodex {
		catalogProvider.Models = codexModels().models
		if !codexAllows(ref.model, modelConfig) {
			if stateless {
				return Selection{}, GenerationModelError{Ref: ref.sessionRef(), Capability: "chat"}
			}
			return Selection{}, modelUnavailable(ref)
		}
	}
	if stateless {
		if pinned, mediaModel := mediaCatalog()[canonical].Models[ref.model]; mediaModel && text(modelConfig["type"]) == "" {
			return Selection{}, GenerationModelError{Ref: ref.sessionRef(), Type: pinned.Type, Capability: "chat"}
		}
		_, known := catalogProvider.Models[ref.model]
		if modelConfig == nil && !known {
			return Selection{}, GenerationModelError{Ref: ref.sessionRef(), Capability: "chat"}
		}
		if kind := text(modelConfig["type"]); kind != "" && kind != "chat" {
			if boolean(modelConfig["disabled"]) || (kind != "image" && kind != "video" && kind != "decision") {
				kind = ""
			}
			return Selection{}, GenerationModelError{Ref: ref.sessionRef(), Type: kind, Capability: "chat"}
		}
	}
	original := ref
	if hook != nil {
		if !knownChatModel(modelConfig, catalogProvider, ref.model) {
			return Selection{}, modelUnavailable(ref)
		}
		selected, err := hook(agent.Name, ref.sessionRef())
		if err != nil {
			return Selection{}, err
		}
		ref = modelRef{provider: selected.ProviderID, model: selected.ID}
		if selected.Variant != nil {
			ref.variant = *selected.Variant
		}
		if ref.provider != original.provider || ref.model == "" {
			return Selection{}, modelUnavailable(ref)
		}
		if ref.model != original.model {
			modelConfig = object(object(entry["models"])[ref.model])
			if !usingCodex && modelConfig == nil && cat == nil {
				providerMeta = r.loadCatalog(ctx)[canonical]
				catalogProvider = providerMeta
			}
			if (usingCodex && !codexAllows(ref.model, modelConfig)) ||
				!knownChatModel(modelConfig, catalogProvider, ref.model) {
				return Selection{}, modelUnavailable(ref)
			}
		}
	}
	auth, err := r.requestCredential(ctx, directory, ref.provider, canonical, providerMeta, entry)
	if err != nil {
		return Selection{}, fmt.Errorf("resolve credentials for provider %q: %w", ref.provider, err)
	}
	usingCodex = ref.provider == "openai" && auth.Codex != nil
	if usingCodex {
		modelConfig = codexModelEntry(ref.model, modelConfig)
	}
	wireModel := firstNonempty(text(modelConfig["modelID"]), text(modelConfig["id"]), ref.model)
	modelMeta, ok := providerMeta.Models[ref.model]
	if !ok {
		modelMeta = providerMeta.Models[wireModel]
	}
	if usingCodex {
		if pinned, found := codexModels().models[ref.model]; found {
			modelMeta = pinned
		}
		modelMeta = codexLimit(modelMeta, wireModel)
		modelMeta.Cost = nil
	}
	modelMeta = withModelConfig(modelMeta, ref.model, modelConfig)
	variantConfig := findVariant(modelConfig["variants"], ref.variant)
	if (stateless || ref != original) && ref.variant != "" && ref.variant != "default" && variantConfig == nil {
		return Selection{}, ModelRouteError(fmt.Sprintf("Variant unavailable for %s/%s: %s", ref.provider, ref.model, ref.variant))
	}
	request := object(agentConfig["request"])
	explicitURL := firstNonempty(os.Getenv("OPCODE_PROVIDER_BASE_URL"), configuredBaseURL(entry))
	baseURL := firstNonempty(explicitURL, providerMeta.API, builtinBaseURL(canonical))
	if usingCodex {
		baseURL = codexRequestURL(explicitURL)
	}
	if baseURL == "" {
		return Selection{}, fmt.Errorf("no base URL for provider %q", ref.provider)
	}
	if !ValidBaseURL(baseURL) {
		return Selection{}, fmt.Errorf("invalid base URL for provider %q", ref.provider)
	}

	var system []string
	if !stateless {
		system = resource.SystemInstructions(directory, cfg)
		if prompt := firstNonempty(text(agentConfig["system"]), text(agentConfig["prompt"]), agent.Prompt); prompt != "" {
			system = append([]string{prompt}, system...)
		}
	}
	body := map[string]any{}
	var compaction string
	for _, entry := range []map[string]any{entry, modelConfig, variantConfig, request} {
		maps.Copy(body, object(entry["body"]))
		compaction = firstNonempty(text(object(object(entry["settings"])["compaction"])["type"]), compaction)
	}
	client := modelClient(ref.provider, canonical, wireModel, baseURL, explicitURL, auth, providerMeta, modelMeta,
		entry, modelConfig, variantConfig, request, body)
	if compaction == "native" {
		if _, ok := client.(llm.NativeCompactor); !ok {
			route := "chat"
			pkg := languagePackage(entry, modelConfig, providerMeta)
			switch {
			case strings.HasSuffix(pkg, "responses"):
				route = "responses"
			case isAnthropic(canonical, pkg):
				route = "messages"
			}
			return Selection{}, UnsupportedCompactionError{ProviderID: ref.provider, ModelID: ref.model, Route: route}
		}
	}
	return Selection{
		Agent: agent.Name, ProviderID: ref.provider, ModelID: ref.model, Variant: ref.variant,
		WireModelID: wireModel, BaseURL: baseURL, Provider: client, Model: modelMeta, SystemPrompts: system,
		Temperature:      firstNumber(body["temperature"], agentConfig["temperature"], agent.Temperature),
		TopP:             firstNumber(body["top_p"], agentConfig["top_p"], agent.TopP),
		Compaction:       object(cfg["compaction"]),
		NativeCompaction: compaction == "native",
		RequestScoped:    hook != nil,
		Codex:            usingCodex,
		WebSocket:        usesResponsesSocket(client, ref.provider, entry),
		CacheTTL: firstNonempty(text(object(object(modelConfig["settings"])["cache"])["ttl"]),
			text(object(object(entry["settings"])["cache"])["ttl"])),
	}, nil
}

func (r *Resolver) loadCatalog(ctx context.Context) catalog.Catalog {
	if r.catalog != nil && os.Getenv("OPENCODE_DISABLE_MODELS_FETCH") == "" {
		fetch, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if cat, err := r.catalog.Get(fetch); err == nil {
			return cat
		}
	}
	return catalog.Fixture()
}

// SelectAgent resolves a native agent and its configured request settings.
func SelectAgent(directory, chosen string, cfg map[string]any) (resource.Agent, map[string]any, error) {
	name := firstNonempty(chosen, text(cfg["default_agent"]), "build")
	entry := AgentSettings(cfg, name)
	if boolean(entry["disabled"]) || boolean(entry["disable"]) {
		return resource.Agent{}, nil, fmt.Errorf("agent %q is disabled", name)
	}
	for _, agent := range resource.LoadAgents(directory, cfg) {
		if agent.Name == name {
			return agent, entry, nil
		}
	}
	if object(object(cfg["agents"])[name]) != nil {
		return resource.Agent{Name: name}, entry, nil
	}
	return resource.Agent{}, nil, fmt.Errorf("unknown agent %q", name)
}

// AgentSettings combines a configured agent's overrides in resolver precedence.
func AgentSettings(cfg map[string]any, name string) map[string]any {
	legacy := object(object(cfg["agent"])[name])
	modern := object(object(cfg["agents"])[name])
	entry := make(map[string]any, len(legacy)+len(modern))
	maps.Copy(entry, legacy)
	maps.Copy(entry, modern)
	return entry
}

// AgentModel returns the catalog reference selected by the agent itself.
func AgentModel(agent resource.Agent, settings map[string]any) map[string]string {
	ref := agentModel(agent, settings)
	if ref.provider == "" {
		return nil
	}
	model := map[string]string{"id": ref.model, "providerID": ref.provider}
	if ref.variant != "" {
		model["variant"] = ref.variant
	}
	return model
}

type modelRef struct{ provider, model, variant string }

func (ref modelRef) sessionRef() session.V2ModelRef {
	model := session.V2ModelRef{ID: ref.model, ProviderID: ref.provider}
	if ref.variant != "" {
		model.Variant = &ref.variant
	}
	return model
}

func knownChatModel(config map[string]any, provider catalog.Provider, id string) bool {
	if kind := text(config["type"]); kind != "" && kind != "chat" {
		return false
	}
	_, found := provider.Models[id]
	return config != nil || found
}

func modelUnavailable(ref modelRef) ModelRouteError {
	return ModelRouteError(fmt.Sprintf("Model unavailable: %s/%s", ref.provider, ref.model))
}

func parseModel(raw any) modelRef {
	if short, ok := raw.(string); ok {
		provider, model, _ := strings.Cut(short, "/")
		model, variant, _ := strings.Cut(model, "#")
		if provider != "" && model != "" {
			return modelRef{provider, model, variant}
		}
	}
	entry := object(raw)
	provider := text(entry["providerID"])
	model := firstNonempty(text(entry["model"]), text(entry["id"]), text(entry["modelID"]))
	if provider == "" || model == "" {
		return modelRef{}
	}
	return modelRef{provider, model, text(entry["variant"])}
}

func agentModel(agent resource.Agent, settings map[string]any) modelRef {
	if ref := parseModel(settings["model"]); ref.provider != "" {
		ref.variant = firstNonempty(ref.variant, text(settings["variant"]))
		return ref
	}
	if agent.Model != nil {
		return modelRef{agent.Model.ProviderID, agent.Model.ModelID, agent.Variant}
	}
	return modelRef{}
}

func providerConfigs(cfg map[string]any) map[string]any {
	providers := make(map[string]any)
	maps.Copy(providers, object(cfg["provider"]))
	maps.Copy(providers, object(cfg["providers"]))
	return providers
}

func providerEnabled(cfg map[string]any, provider string) bool {
	enabled := stringList(cfg["enabled_providers"])
	if text(object(object(cfg["providers"])[provider])["activation"]) == "disabled" || text(object(object(cfg["provider"])[provider])["activation"]) == "disabled" {
		return false
	}
	return (enabled == nil || slices.Contains(enabled, provider)) && !slices.Contains(stringList(cfg["disabled_providers"]), provider)
}

func defaultConfiguredModel(providers, cfg map[string]any, usingCodex bool) modelRef {
	for _, providerID := range slices.Sorted(maps.Keys(providers)) {
		if !providerEnabled(cfg, providerID) {
			continue
		}
		models := object(object(providers[providerID])["models"])
		for _, modelID := range slices.Sorted(maps.Keys(models)) {
			entry := object(models[modelID])
			if usingCodex && providerID == "openai" && !codexAllows(modelID, entry) {
				continue
			}
			if !boolean(entry["disabled"]) {
				return modelRef{provider: providerID, model: modelID}
			}
		}
	}
	return modelRef{}
}

func defaultCatalogModel(cat catalog.Catalog, credentials map[string]bool, providers, cfg map[string]any, usingCodex bool) modelRef {
	for _, providerID := range slices.Sorted(maps.Keys(cat)) {
		provider := cat[providerID]
		entry := object(providers[providerID])
		if !providerEnabled(cfg, providerID) || !providerConnected(providerID, provider, entry, credentials) {
			continue
		}
		if usingCodex && providerID == "openai" {
			if id := codexDefault(object(entry["models"])); id != "" {
				return modelRef{provider: providerID, model: id}
			}
			continue
		}
		for _, modelID := range slices.Sorted(maps.Keys(provider.Models)) {
			if !boolean(object(object(entry["models"])[modelID])["disabled"]) {
				return modelRef{provider: providerID, model: modelID}
			}
		}
	}
	return modelRef{}
}

func findVariant(raw any, id string) map[string]any {
	if id == "" || id == "default" {
		return nil
	}
	for _, item := range list(raw) {
		if entry := object(item); text(entry["id"]) == id {
			return entry
		}
	}
	return object(object(raw)[id])
}
