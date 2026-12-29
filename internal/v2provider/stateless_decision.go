package v2provider

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/provider/decision"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
	"github.com/rotemmiz/opcode42/internal/session"
)

// ResolveStatelessDecision selects a decision model from the daemon's base configuration.
func (r *Resolver) ResolveStatelessDecision(ctx context.Context, model session.V2ModelRef) (decision.Client, error) {
	selected, err := r.resolveMediaModel(ctx, model, "decision", "")
	if err != nil {
		return decision.Client{}, err
	}
	profile, supported := decisionProvider(selected.Package)
	if !supported {
		return decision.Client{}, selected.unsupported()
	}
	settings, headers, body := selected.Settings, selected.Headers, selected.Body
	if profile.imageOptIn && headers["typesafe-danger-zone-images"] == "" {
		headers["typesafe-danger-zone-images"] = "true"
	}
	if profile.metadataKey == "openai-compatible" {
		profile.metadataKey = firstNonempty(text(settings["provider"]), profile.metadataKey)
	}
	baseURL := firstNonempty(selected.BaseURL, profile.baseURL)
	if profile.protocol == decision.CloudflareRun {
		baseURL = cloudflareRunURL(baseURL, settings)
	}
	baseURL, err = generationBaseURL(model, baseURL)
	if err != nil {
		return decision.Client{}, err
	}
	auth, err := r.mediaCredential(ctx, selected)
	if err != nil {
		return decision.Client{}, err
	}
	key := firstNonempty(auth.APIKey, text(settings["apiKey"]))
	if profile.protocol == decision.Google && key != "" {
		headers["x-goog-api-key"], key = key, ""
	}
	if profile.metadataKey == "cloudflare-ai-gateway" {
		applyDecisionGatewaySettings(settings, headers)
		key = firstNonempty(text(settings["gatewayApiKey"]), key)
	}
	for from, to := range map[string]string{
		"promptCacheKey": "prompt_cache_key", "promptCacheOptions": "prompt_cache_options", "safetyIdentifier": "safety_identifier",
	} {
		if value, present := settings[from]; present && body[to] == nil && profile.protocol == decision.OpenAI {
			body[to] = value
		}
	}
	return decision.Client{
		HTTP:     openai.New(openai.Options{BaseURL: baseURL, APIKey: key, Headers: headers, Encoding: text(settings["encoding"])}),
		Protocol: profile.protocol, Model: selected.WireID, MetadataKey: profile.metadataKey,
		MediaInput: firstNonempty(selected.MediaInput, profile.media), Resolution: text(settings["mediaResolution"]), Body: body,
	}, nil
}

type decisionProfile struct {
	protocol    decision.Protocol
	metadataKey string
	baseURL     string
	media       string
	imageOptIn  bool
}

func decisionProvider(pack string) (decisionProfile, bool) {
	const namespace = "@opencode/ai/providers/"
	if !strings.HasPrefix(pack, namespace) || !strings.HasSuffix(pack, "/decisions") {
		return decisionProfile{}, false
	}
	switch strings.TrimSuffix(strings.TrimPrefix(pack, namespace), "/decisions") {
	case "typesafe-ai":
		return decisionProfile{decision.SystemOne, "typesafe", "https://api.typesafe.ai/v1", "assets", true}, true
	case "openai-compatible":
		return decisionProfile{decision.SystemOne, "openai-compatible", "", "root", false}, true
	case "openrouter":
		return decisionProfile{decision.SystemOne, "openrouter", "https://openrouter.ai/api/v1", "state", false}, true
	case "baseten":
		return decisionProfile{decision.SystemOne, "baseten", "https://inference.baseten.co/v1", "state.messages", false}, true
	case "digitalocean":
		return decisionProfile{decision.SystemOne, "digitalocean", "https://inference.do-ai.run/v1", "assets", true}, true
	case "opencode":
		return decisionProfile{decision.SystemOne, "opencode", "https://opencode.ai/inference/systemone/v1", "assets", true}, true
	case "google":
		return decisionProfile{decision.Google, "google", "https://generativelanguage.googleapis.com/v1beta", "", false}, true
	case "vercel-ai-gateway":
		return decisionProfile{decision.OpenAI, "vercel-ai-gateway", "https://ai-gateway.vercel.sh/v1", "", false}, true
	case "cloudflare-workers-ai":
		return decisionProfile{decision.CloudflareRun, "cloudflare-workers-ai", "", "root", false}, true
	case "cloudflare-ai-gateway":
		return decisionProfile{decision.CloudflareRun, "cloudflare-ai-gateway", "", "root", false}, true
	default:
		return decisionProfile{}, false
	}
}

func cloudflareRunURL(baseURL string, settings map[string]any) string {
	baseURL = strings.TrimRight(baseURL, "/")
	account := firstNonempty(text(settings["accountId"]), os.Getenv("CLOUDFLARE_ACCOUNT_ID"))
	if account != "" && (baseURL == "" || strings.Contains(baseURL, "${CLOUDFLARE_ACCOUNT_ID}")) {
		return "https://api.cloudflare.com/client/v4/accounts/" + url.PathEscape(account) + "/ai/run"
	}
	switch {
	case strings.HasSuffix(baseURL, "/ai/v1"):
		return strings.TrimSuffix(baseURL, "/v1") + "/run"
	case strings.HasSuffix(baseURL, "/ai"):
		return baseURL + "/run"
	case strings.HasSuffix(baseURL, "/ai/run"):
		return baseURL
	default:
		return ""
	}
}

func applyDecisionGatewaySettings(settings map[string]any, headers map[string]string) {
	headers["cf-aig-gateway-id"] = firstNonempty(strings.TrimSpace(text(settings["gatewayId"])), "default")
	for name, header := range map[string]string{
		"metadata": "cf-aig-metadata", "cacheTtl": "cf-aig-cache-ttl", "cacheKey": "cf-aig-cache-key",
		"skipCache": "cf-aig-skip-cache", "collectLog": "cf-aig-collect-log",
	} {
		if value, exists := settings[name]; exists && headers[header] == "" {
			switch item := value.(type) {
			case string:
				headers[header] = item
			default:
				raw, _ := json.Marshal(item)
				headers[header] = string(raw)
			}
		}
	}
}
