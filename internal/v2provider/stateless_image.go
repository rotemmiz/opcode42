package v2provider

import (
	"context"
	"net/url"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/provider/imagegen"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
	"github.com/rotemmiz/opcode42/internal/session"
)

// ResolveStatelessImage selects an image model using global configuration and credentials.
func (r *Resolver) ResolveStatelessImage(ctx context.Context, model session.V2ModelRef) (imagegen.Client, error) {
	return r.ResolveImage(ctx, "", model)
}

// ResolveImage selects a location's image model. An empty directory uses the server configuration.
func (r *Resolver) ResolveImage(ctx context.Context, directory string, model session.V2ModelRef) (imagegen.Client, error) {
	selected, err := r.resolveMediaModel(ctx, model, "image", directory)
	if err != nil {
		return imagegen.Client{}, err
	}
	profile, supported := imageProvider(selected.Package)
	if !supported {
		return imagegen.Client{}, selected.unsupported()
	}
	settings, headers := selected.Settings, selected.Headers
	baseURL := firstNonempty(selected.BaseURL, profile.baseURL)
	if profile.protocol == imagegen.WorkersAI {
		baseURL = cloudflareRunURL(baseURL, settings)
	}
	if profile.protocol == imagegen.Alibaba && selected.BaseURL == "" {
		baseURL = alibabaImageURL(settings)
	}
	query := url.Values{}
	for key, value := range object(settings["queryParams"]) {
		if param, ok := value.(string); ok {
			query.Set(key, param)
		}
	}
	if profile.metadataKey == "azure" {
		baseURL = azureImageURL(baseURL, selected.WireID, settings, query)
	}
	baseURL, err = generationBaseURL(model, baseURL)
	if err != nil {
		return imagegen.Client{}, err
	}
	auth, err := r.mediaCredential(ctx, selected)
	if err != nil {
		return imagegen.Client{}, err
	}
	bearer := firstNonempty(auth.APIKey, text(settings["apiKey"]), text(settings["accessToken"]))
	if profile.authHeader != "" && bearer != "" && !auth.OAuth {
		headers[profile.authHeader], bearer = bearer, ""
	}
	if profile.metadataKey == "openai-compatible" {
		profile.metadataKey = firstNonempty(text(settings["provider"]), profile.metadataKey)
	}
	if profile.metadataKey == "openai" {
		for name, header := range map[string]string{"organization": "openai-organization", "project": "openai-project"} {
			if value := text(settings[name]); value != "" && headers[header] == "" {
				headers[header] = value
			}
		}
		if auth.Codex != nil {
			baseURL = codexRequestURL(selected.BaseURL)
			for key, value := range codexHeaders(auth.Codex) {
				if headers[key] == "" {
					headers[key] = value
				}
			}
		}
	}
	// Stock permits configured keyless OpenAI and Azure hosts through these packages.
	keyless := selected.provider != nil && (profile.metadataKey == "openai" || profile.metadataKey == "azure")
	return imagegen.Client{
		HTTP:     openai.New(openai.Options{BaseURL: baseURL, APIKey: bearer, Headers: headers, Encoding: text(settings["encoding"])}),
		Protocol: profile.protocol, Model: selected.WireID, MetadataKey: profile.metadataKey,
		Native: mediaNativeOptions(settings), Body: selected.Body, Query: query,
		JSONEdits: strings.HasPrefix(baseURL, "https://chatgpt.com/"),
		AuthMissing: !keyless && bearer == "" && headers["authorization"] == "" &&
			(profile.authHeader == "" || headers[profile.authHeader] == ""),
	}, nil
}

type imageProfile struct {
	protocol    imagegen.Protocol
	metadataKey string
	baseURL     string
	authHeader  string
}

func imageProvider(pack string) (imageProfile, bool) {
	const namespace = "@opencode/ai/providers/"
	if !strings.HasPrefix(pack, namespace) || !strings.HasSuffix(pack, "/images") {
		return imageProfile{}, false
	}
	switch strings.TrimSuffix(strings.TrimPrefix(pack, namespace), "/images") {
	case "openai":
		return imageProfile{imagegen.OpenAI, "openai", "https://api.openai.com/v1", ""}, true
	case "openai-compatible":
		return imageProfile{imagegen.OpenAI, "openai-compatible", "", ""}, true
	case "azure":
		return imageProfile{imagegen.OpenAI, "azure", "", "api-key"}, true
	case "digitalocean":
		return imageProfile{imagegen.OpenAI, "digitalocean", "https://inference.do-ai.run/v1", ""}, true
	case "openrouter":
		return imageProfile{imagegen.OpenRouter, "openrouter", "https://openrouter.ai/api/v1", ""}, true
	case "vercel-ai-gateway":
		return imageProfile{imagegen.Vercel, "vercel-ai-gateway", "https://ai-gateway.vercel.sh/v1", ""}, true
	case "google":
		return imageProfile{imagegen.Google, "google", "https://generativelanguage.googleapis.com/v1beta", "x-goog-api-key"}, true
	case "google-vertex":
		return imageProfile{imagegen.Google, "vertex", "", "x-goog-api-key"}, true
	case "xai":
		return imageProfile{imagegen.XAI, "xai", "https://api.x.ai/v1", ""}, true
	case "zai":
		return imageProfile{imagegen.ZAI, "zai", "https://api.z.ai/api/paas/v4", ""}, true
	case "alibaba":
		return imageProfile{imagegen.Alibaba, "alibaba", "", ""}, true
	case "minimax":
		return imageProfile{imagegen.MiniMax, "minimax", "https://api.minimax.io/v1", ""}, true
	case "meta":
		return imageProfile{imagegen.Meta, "meta", "https://api.meta.ai/v1", ""}, true
	case "cloudflare-workers-ai":
		return imageProfile{imagegen.WorkersAI, "cloudflare-workers-ai", "", ""}, true
	default:
		return imageProfile{}, false
	}
}

func azureImageURL(baseURL, model string, settings map[string]any, query url.Values) string {
	if baseURL == "" {
		if resource := strings.TrimSpace(text(settings["resourceName"])); resource != "" {
			baseURL = "https://" + resource + ".openai.azure.com/openai"
		}
	}
	baseURL = strings.TrimRight(baseURL, "/")
	parsed, _ := url.Parse(baseURL)
	native := parsed != nil && strings.HasSuffix(parsed.Hostname(), ".openai.azure.com")
	deployment := boolean(settings["useDeploymentBasedUrls"])
	if (native || deployment) && query.Get("api-version") == "" {
		query.Set("api-version", firstNonempty(text(settings["apiVersion"]), "v1"))
	}
	if deployment {
		return strings.TrimSuffix(baseURL, "/v1") + "/deployments/" + url.PathEscape(model)
	}
	if native && !strings.HasSuffix(baseURL, "/v1") {
		return baseURL + "/v1"
	}
	return baseURL
}

func alibabaImageURL(settings map[string]any) string {
	region, workspace := text(settings["region"]), text(settings["workspaceID"])
	host := map[string]string{
		"ap-southeast-1": "dashscope-intl.aliyuncs.com", "cn-beijing": "dashscope.aliyuncs.com",
		"cn-hongkong": "cn-hongkong.dashscope.aliyuncs.com", "us-east-1": "dashscope-us.aliyuncs.com",
	}[region]
	if workspace != "" && region != "" {
		host = workspace + "." + region + ".maas.aliyuncs.com"
	}
	if host == "" {
		return ""
	}
	return "https://" + host + "/api/v1"
}
