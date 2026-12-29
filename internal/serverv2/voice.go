package serverv2

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/oauth"
	"github.com/rotemmiz/opcode42/internal/opencodeconsole"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type voiceEngine struct {
	id, provider, api, baseURL, unavailable string
	transports                              []string
}

var voiceEngines = []voiceEngine{
	{"openai-live", "openai", "live", "https://api.openai.com/v1",
		"GPT-Live needs an OpenAI API key (a stored key or OPENAI_API_KEY) or an OpenCode Console connection on the server. ChatGPT sign-in can't start voice sessions.", []string{"webrtc"}},
	{"openai-realtime", "openai", "realtime", "https://api.openai.com/v1",
		"Voice needs an OpenAI API key on the server (a stored key or OPENAI_API_KEY). ChatGPT sign-in can't start voice sessions.", []string{"webrtc", "websocket"}},
	{"xai-realtime", "xai", "realtime", "https://api.x.ai/v1",
		"Voice needs an xAI API key on the server (a stored key or XAI_API_KEY).", []string{"websocket"}},
	{"gemini-live", "google", "bidi-generate-content", "https://generativelanguage.googleapis.com/v1beta",
		"Voice needs a Google API key on the server (a stored key, GEMINI_API_KEY, GOOGLE_GENERATIVE_AI_API_KEY, or GOOGLE_API_KEY).", []string{"websocket"}},
}

type voiceModel struct {
	Model      string   `json:"model"`
	Name       string   `json:"name"`
	Engine     string   `json:"engine"`
	Provider   string   `json:"provider"`
	Transports []string `json:"transports"`
	Available  bool     `json:"available"`
}

type voiceOffer struct {
	voiceModel
	engine     voiceEngine
	connection integrationConnection
	wireID     string
	baseURL    string
}

type voiceRoutes struct {
	oauth  *oauthCredentials
	client *http.Client
}

func (routes voiceRoutes) models(w http.ResponseWriter, r *http.Request) {
	offers, err := routes.offered(r.Context())
	if err != nil {
		writeServiceUnavailable(w, "", "Could not load voice models")
		return
	}
	response := struct {
		Models  []voiceModel `json:"models"`
		Default string       `json:"default,omitempty"`
	}{Models: make([]voiceModel, 0, len(offers))}
	for _, offer := range offers {
		response.Models = append(response.Models, offer.voiceModel)
		if response.Default == "" && offer.Available {
			response.Default = offer.Model
		}
	}
	writeJSON(w, http.StatusOK, dataResponse[any]{response})
}

func (routes voiceRoutes) session(w http.ResponseWriter, r *http.Request) {
	var input voiceInput
	if !decodeMutation(w, r, "voiceSession", &input) {
		return
	}
	ctx := r.Context()
	offers, err := routes.offered(ctx)
	if err != nil {
		writeServiceUnavailable(w, "", "Could not load voice models")
		return
	}
	index := slices.IndexFunc(offers, func(offer voiceOffer) bool { return offer.Model == input.Model })
	if index < 0 {
		models := make([]string, 0, len(offers))
		for _, offer := range offers {
			models = append(models, offer.Model)
		}
		listed := "none"
		if len(models) > 0 {
			listed = strings.Join(models, ", ")
		}
		writeGenerationInputError(w, "", "Unsupported voice model: "+input.Model+". This server lists "+listed+".")
		return
	}
	offer := offers[index]
	if !offer.Available || !v2provider.ValidBaseURL(offer.baseURL) {
		writeServiceUnavailable(w, offer.engine.provider, offer.engine.unavailable)
		return
	}
	access, err := routes.credential(ctx, config.GlobalConfigDir(), offer.connection)
	if err != nil {
		writeServiceUnavailable(w, offer.Provider, err.Error())
		return
	}
	if access == nil || (offer.Provider != "opencode" && access.Type != "key") {
		writeServiceUnavailable(w, offer.engine.provider, offer.engine.unavailable)
		return
	}
	if !slices.Contains(offer.Transports, input.Transport.Type) {
		writeGenerationInputError(w, "", offer.wireID+" only supports "+strings.Join(offer.Transports, ", ")+" transport")
		return
	}
	transport, err := routes.connect(ctx, input, offer, *access)
	if err != nil {
		writeVoiceError(w, offer, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[map[string]any]{map[string]any{"transport": transport}})
}

func (routes voiceRoutes) offered(ctx context.Context) ([]voiceOffer, error) {
	directory := config.GlobalConfigDir()
	integrations := routes.oauth.integrations
	documents, err := integrations.config.v2Loader().Documents(directory)
	if err != nil {
		return nil, err
	}
	registry, err := integrations.registry(ctx, directory, documents)
	if err != nil {
		return nil, err
	}
	policies, err := loadPermissionConfig(documents)
	if err != nil {
		return nil, err
	}
	cfg := config.MergeDocuments(documents)
	saved, err := integrations.credentials.store.Connections(ctx)
	if err != nil {
		return nil, err
	}
	sources := make(map[string]integrationConnection, 4)
	for _, provider := range []string{"openai", "opencode", "xai", "google"} {
		info := projectIntegration(registry.entries[provider], saved[provider])
		for _, connection := range info.Connections {
			if connection.Type == "env" || connection.Method == "key" || provider == "opencode" && connection.Method == "oauth" {
				sources[provider] = connection
				break
			}
		}
	}
	codex := false
	if sources["openai"].Type != "" {
		selected, err := integrations.credentials.store.SelectedOAuthConnection(ctx, "openai")
		if err != nil {
			return nil, err
		}
		codex = selected != nil && oauth.IsCodexMethod(selected.MethodID)
	}
	var offers []voiceOffer
	for _, engine := range voiceEngines {
		provider := engine.provider
		connection := sources[provider]
		modelConfig := cfg
		if engine.id == "openai-live" && connection.Type == "" && sources["opencode"].Type != "" {
			provider, connection = "opencode", sources["opencode"]
		}
		connected := connection.Type != ""
		if connected && (permissionRuleEffect(policies.policies, "provider.use", provider) == permissionDeny ||
			permissionRuleEffect(policies.policies, "integration.use", provider) == permissionDeny) {
			continue
		}
		if provider == "openai" && codex {
			continue
		}
		if provider == "opencode" {
			access, _ := routes.credential(ctx, directory, connection)
			if access != nil {
				remote, _ := routes.oauth.cachedConsoleCapabilities(ctx, access)
				var definitions map[string]any
				if json.Unmarshal(remote.VoiceProvider, &definitions) == nil && definitions != nil {
					remoteConfig := map[string]any{"providers": map[string]any{"opencode": definitions}}
					modelConfig = config.MergeDocuments([]map[string]any{remoteConfig, cfg})
				}
			}
		}
		for _, model := range v2provider.VoiceModels(modelConfig, provider, engine.api, connected) {
			baseURL := engine.baseURL
			if provider == "opencode" {
				baseURL = model.BaseURL
			}
			offers = append(offers, voiceOffer{
				voiceModel: voiceModel{Model: model.ID, Name: model.Name, Engine: engine.id,
					Provider: provider, Available: connected, Transports: engine.transports},
				engine: engine, connection: connection, wireID: model.WireID, baseURL: baseURL,
			})
		}
	}
	return offers, nil
}

func (routes voiceRoutes) credential(ctx context.Context, directory string,
	connection integrationConnection,
) (*opencodeconsole.Credential, error) {
	if connection.Type == "env" {
		return &opencodeconsole.Credential{Type: "key", Key: os.Getenv(connection.Name)}, nil
	}
	if connection.ID == nil {
		return nil, nil
	}
	entry, err := routes.oauth.integrations.credentials.store.Get(ctx, *connection.ID)
	if err != nil || entry == nil {
		return nil, err
	}
	return routes.oauth.consoleCredentialValue(ctx, directory, *entry)
}
