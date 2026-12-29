package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/websearch"
)

type webSearchRoutes struct {
	config      *configRoutes
	credentials *credential.Store
	console     *oauthCredentials
	client      *websearch.Client
}

type searchProvider struct {
	websearch.Provider
	run func(context.Context, string) ([]websearch.Result, error)
}

func (routes webSearchRoutes) serve(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	query := r.Method == http.MethodPost
	var input struct {
		Query      string `json:"query"`
		ProviderID string `json:"providerID"`
	}
	if query && !decodeMutation(w, r, "webSearch", &input) {
		return
	}
	location, directory, ok := catalogLocation(w, r, routes.config.cwd)
	if !ok {
		return
	}
	scope, err := routes.config.location(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	providers, selection, err := routes.providers(r.Context(), directory, scope)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if !query {
		items := make([]websearch.Provider, 0, len(providers))
		for _, provider := range providers {
			items = append(items, provider.Provider)
		}
		order := collate.New(language.English)
		slices.SortStableFunc(items, func(a, b websearch.Provider) int { return order.CompareString(a.Name, b.Name) })
		writeJSON(w, http.StatusOK, scopedCatalog{location, items})
		return
	}
	id, _ := selection.(string)
	if input.ProviderID != "" {
		id = input.ProviderID
	}
	if selection == false && input.ProviderID == "" {
		writeSearchInvalid(w, "websearch_disabled", "", "Web search is disabled")
		return
	}
	if len(providers) != 0 && id == "random" && input.ProviderID == "" {
		id, results, err := scope.webSearch.run(r.Context(), providers, input.Query)
		writeSearchResult(w, location, id, results, err)
		return
	}
	for _, provider := range providers {
		if provider.ID == id && id != "" {
			results, err := provider.run(r.Context(), input.Query)
			writeSearchResult(w, location, id, results, err)
			return
		}
	}
	if input.ProviderID != "" {
		writeSearchInvalid(w, "websearch_provider_not_found", "providerID", "Web search provider not found: "+id)
		return
	}
	writeSearchInvalid(w, "websearch_provider_required", "providerID", "Web search provider is required")
}

func (routes webSearchRoutes) providers(ctx context.Context, directory string, scope *configLocation) ([]searchProvider, any, error) {
	documents := config.EntryDocuments(scope.pluginEntries())
	var selection, configured any
	providers := make([]searchProvider, 0, len(websearch.Builtins))
	for _, provider := range websearch.Builtins {
		providers = append(providers, searchProvider{provider, func(ctx context.Context, query string) ([]websearch.Result, error) {
			key, err := routes.key(ctx, provider.ID)
			if err != nil {
				return nil, err
			}
			return routes.client.Query(ctx, provider.ID, query, key, "opencode/stable/"+routes.config.version+"/opcode42")
		}})
	}
	if routes.console != nil {
		value, capabilities := routes.console.consoleCapabilities(ctx, directory)
		if capabilities.WebSearch {
			providers = append(providers, searchProvider{websearch.Provider{ID: "opencode", Name: "OpenCode Web Search"}, value.Search})
			configured = "opencode"
		}
	}
	workers, err := routes.config.plugins.load(ctx, directory)
	if err != nil {
		return nil, nil, err
	}
	for _, worker := range workers {
		if !worker.EditsWebSearch() {
			continue
		}
		raw, err := worker.Call(ctx, "websearch.apply", selection)
		if err != nil {
			return nil, nil, err
		}
		var reply struct {
			Providers []websearch.Provider
			Selection any
		}
		if err := json.Unmarshal(raw, &reply); err != nil {
			return nil, nil, err
		}
		selection = reply.Selection
		for _, descriptor := range reply.Providers {
			provider := searchProvider{descriptor, func(ctx context.Context, query string) ([]websearch.Result, error) {
				raw, err := worker.Call(ctx, "websearch.execute", map[string]string{"providerID": descriptor.ID, "query": query})
				if err != nil {
					return nil, err
				}
				return websearch.DecodeResults(raw)
			}}
			index := slices.IndexFunc(providers, func(item searchProvider) bool { return item.ID == provider.ID })
			if index == -1 {
				providers = append(providers, provider)
			} else {
				providers[index] = provider
			}
		}
	}
	for _, document := range documents {
		switch value := document["websearch"].(type) {
		case bool:
			if !value {
				configured = false
			}
		case map[string]any:
			if id, ok := value["provider"].(string); ok {
				configured = id
			}
		}
	}
	if configured != nil {
		selection = configured
	}
	policies, err := loadPermissionConfig(documents)
	if err != nil {
		return nil, nil, err
	}
	return slices.DeleteFunc(providers, func(provider searchProvider) bool {
		return permissionRuleEffect(policies.policies, "websearch.use", provider.ID) == permissionDeny ||
			permissionRuleEffect(policies.policies, "integration.use", provider.ID) == permissionDeny
	}), selection, nil
}

func (routes webSearchRoutes) key(ctx context.Context, id string) (string, error) {
	if routes.credentials != nil {
		entry, err := routes.credentials.Active(ctx, id)
		if err != nil {
			return "", err
		}
		if entry != nil {
			var value struct{ Type, Key string }
			if err := json.Unmarshal(entry.Value, &value); err != nil || value.Type != "key" {
				return "", err
			}
			return value.Key, nil
		}
	}
	return os.Getenv(strings.ToUpper(id) + "_API_KEY"), nil
}

func writeSearchInvalid(w http.ResponseWriter, kind, field, message string) {
	writeJSON(w, http.StatusBadRequest, struct {
		invalidRequestError
		Field string `json:"field,omitempty"`
	}{invalidRequestError{apiError{Tag: "InvalidRequestError", Message: message}, kind}, field})
}

func writeSearchResult(w http.ResponseWriter, location sessionLocation, provider string, results []websearch.Result, err error) {
	if err != nil {
		writeServiceUnavailable(w, provider, "Web search request failed: "+provider)
		return
	}
	if results == nil {
		results = []websearch.Result{}
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, struct {
		ProviderID string             `json:"providerID"`
		Results    []websearch.Result `json:"results"`
	}{provider, results}})
}

type searchCooldown struct {
	until time.Time
	err   error
}

type webSearchState struct {
	mu        sync.Mutex
	preferred string
	cooldowns map[string]searchCooldown
}

func (state *webSearchState) run(ctx context.Context, providers []searchProvider, query string) (string, []websearch.Result, error) {
	pending := slices.Clone(providers)
	var id string
	var err error
	for len(pending) != 0 {
		index, cooldown := state.pick(pending)
		if index == -1 {
			return cooldown.id, nil, cooldown.err
		}
		provider := pending[index]
		var results []websearch.Result
		id = provider.ID
		results, err = provider.run(ctx, query)
		if err == nil {
			return id, results, nil
		}
		until := searchRetry(err, time.Now())
		if until.IsZero() {
			break
		}
		state.mu.Lock()
		if state.cooldowns == nil {
			state.cooldowns = make(map[string]searchCooldown)
		}
		state.cooldowns[id] = searchCooldown{until, err}
		state.mu.Unlock()
		pending = slices.Delete(pending, index, index+1)
	}
	return id, nil, err
}

type blockedSearchProvider struct {
	id  string
	err error
}

func (state *webSearchState) pick(pending []searchProvider) (int, blockedSearchProvider) {
	state.mu.Lock()
	defer state.mu.Unlock()
	now := time.Now()
	var available []int
	var blocked blockedSearchProvider
	for i, provider := range pending {
		cooldown := state.cooldowns[provider.ID]
		if cooldown.until.After(now) {
			if blocked.err == nil {
				blocked = blockedSearchProvider{provider.ID, cooldown.err}
			}
			continue
		}
		delete(state.cooldowns, provider.ID)
		if state.preferred == provider.ID {
			return i, blockedSearchProvider{}
		}
		available = append(available, i)
	}
	if len(available) == 0 {
		return -1, blocked
	}
	index := available[rand.IntN(len(available))]
	state.preferred = pending[index].ID
	return index, blockedSearchProvider{}
}

func searchRetry(err error, now time.Time) time.Time {
	var response *websearch.HTTPError
	if errors.Is(err, websearch.ErrTool) {
		return now.Add(15 * time.Minute)
	}
	if !errors.As(err, &response) {
		return time.Time{}
	}
	switch response.Status {
	case 402, 432:
		return now.Add(15 * time.Minute)
	case 429:
		value := strings.TrimSpace(response.RetryAfter)
		if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds >= 0 && seconds <= float64((1<<63-1)/time.Second) {
			return now.Add(time.Duration(seconds * float64(time.Second)))
		}
		if date, err := http.ParseTime(value); err == nil {
			return date
		}
		return now.Add(time.Minute)
	}
	return time.Time{}
}
