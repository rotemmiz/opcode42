package v2provider

import (
	"context"
	"net/url"
	"slices"

	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
	"github.com/rotemmiz/opcode42/internal/engine/provider/video"
	"github.com/rotemmiz/opcode42/internal/session"
)

// ResolveVideo selects a location’s video model. An empty directory uses the server configuration.
func (r *Resolver) ResolveVideo(ctx context.Context, directory string, model session.V2ModelRef) (video.Client, error) {
	selected, err := r.resolveMediaModel(ctx, model, "video", directory)
	if err != nil {
		return video.Client{}, err
	}
	protocol, baseURL, keyEnv := videoProvider(selected.Package)
	if protocol == "" {
		return video.Client{}, selected.unsupported()
	}
	baseURL, err = generationBaseURL(model, firstNonempty(selected.BaseURL, baseURL))
	if err != nil {
		return video.Client{}, err
	}
	if !slices.Contains(selected.Env, keyEnv) {
		selected.Env = append(slices.Clone(selected.Env), keyEnv)
	}
	auth, err := r.mediaCredential(ctx, selected)
	if err != nil {
		return video.Client{}, err
	}
	key := firstNonempty(auth.APIKey, text(selected.Settings["apiKey"]), text(selected.Settings["accessToken"]))
	header := "authorization"
	if protocol == video.Google && !auth.OAuth {
		header = "x-goog-api-key"
		if key != "" {
			selected.Headers[header], key = key, ""
		}
	}
	query := url.Values{}
	for name, value := range object(selected.Settings["queryParams"]) {
		if value, ok := value.(string); ok {
			query.Set(name, value)
		}
	}
	missing := ""
	if key == "" && selected.Headers[header] == "" {
		missing = keyEnv
	}
	return video.Client{
		HTTP:  openai.New(openai.Options{BaseURL: baseURL, APIKey: key, Headers: selected.Headers, Encoding: text(selected.Settings["encoding"])}),
		Model: selected.WireID, Protocol: protocol, Native: mediaNativeOptions(selected.Settings), Body: selected.Body, Query: query,
		MissingCredential: missing,
	}, nil
}

// SessionVideoModels lists available video models and the location's preferred one.
func (r *Resolver) SessionVideoModels(ctx context.Context, directory string) ([]session.V2ModelRef, session.V2ModelRef, error) {
	inventory, preferred, err := r.sessionMediaModels(ctx, directory, "video")
	var models []session.V2ModelRef
	for _, model := range inventory.Models {
		models = append(models, parseModel(model).sessionRef())
	}
	return models, preferred.sessionRef(), err
}

func videoProvider(entrypoint string) (video.Protocol, string, string) {
	const prefix = "@opencode/ai/providers/"
	switch entrypoint {
	case prefix + "openrouter/videos":
		return video.OpenRouter, "https://openrouter.ai/api/v1", "OPENROUTER_API_KEY"
	case prefix + "xai/videos":
		return video.XAI, "https://api.x.ai/v1", "XAI_API_KEY"
	case prefix + "volcengine/videos":
		return video.Seedance, "https://ark.cn-beijing.volces.com/api/v3", "ARK_API_KEY"
	case prefix + "byteplus/videos":
		return video.Seedance, "https://ark.ap-southeast.bytepluses.com/api/v3", "BYTEPLUS_API_KEY"
	case prefix + "minimax/videos":
		return video.MiniMax, "https://api.minimax.io", "MINIMAX_API_KEY"
	case prefix + "google/videos":
		return video.Google, "https://generativelanguage.googleapis.com/v1beta", "GOOGLE_GENERATIVE_AI_API_KEY"
	default:
		return "", "", ""
	}
}
