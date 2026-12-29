package v2provider

import (
	"encoding/json"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/credstore"
	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/anthropic"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
)

func modelClient(providerID, canonical, wireModel, baseURL, explicitURL string, auth requestAuth,
	provider catalog.Provider, model catalog.Model,
	entry, modelConfig, variant, request, body map[string]any,
) llm.Provider {
	settings := object(entry["settings"])
	options := object(entry["options"])
	headers := make(map[string]string)
	usingCodex := providerID == "openai" && auth.Codex != nil
	if usingCodex {
		headers = codexHeaders(auth.Codex)
	}
	for _, scope := range []map[string]any{options, settings, entry, modelConfig, variant, request} {
		addModelHeaders(headers, object(scope["headers"]))
	}
	capability := llm.Capability{
		ToolCalls: model.ToolCall, Reasoning: model.Reasoning,
		Vision: model.HasModality("image"), PDFInput: model.HasModality("pdf"),
	}
	providerPackage := languagePackage(entry, modelConfig, provider)
	if isAnthropic(canonical, providerPackage) {
		baseURL = strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
		opts := anthropic.Options{
			BaseURL: baseURL, APIKey: auth.APIKey, Model: wireModel, Headers: headers, Capability: capability,
			RequireFinish: true, EncodePDF: true,
		}
		if auth.OAuth {
			opts.APIKey = ""
			delete(headers, "x-api-key")
			headers["authorization"] = "Bearer " + auth.APIKey
		}
		return anthropic.New(opts)
	}
	if auth.OAuth {
		delete(headers, "authorization")
	}
	opts := openai.Options{
		BaseURL: baseURL, APIKey: auth.APIKey, Model: wireModel, Headers: headers, Capability: capability,
		RequireFinish: true, EncodePDF: true,
		Encoding: firstNonempty(text(settings["encoding"]), text(options["encoding"])),
	}
	if usingCodex {
		if opts.Encoding == "" && explicitURL == "" {
			opts.Encoding = "zstd"
		}
		opts.ServiceTier = text(body["service_tier"])
		reasoning := object(body["reasoning"])
		opts.ReasoningEffort = firstNonempty(
			text(reasoning["effort"]), text(object(variant["settings"])["reasoningEffort"]),
			text(object(modelConfig["settings"])["reasoningEffort"]), text(settings["reasoningEffort"]),
		)
		if opts.ReasoningEffort != "" {
			opts.ReasoningSummary = firstNonempty(text(reasoning["summary"]), text(object(variant["settings"])["reasoningSummary"]), "auto")
		}
		return openai.NewResponses(opts, providerID)
	}
	switch providerPackage {
	case "@opencode/ai/providers/openai", "@opencode/ai/providers/openai/responses":
		return openai.NewResponses(opts, providerID)
	case "@opencode/ai/providers/xai":
		return openai.NewEndpointResponses(opts, providerID)
	case "@opencode/ai/providers/openai-compatible", "@ai-sdk/openai-compatible":
		opts.UseMaxCompletionTokens = compatibleCompletionLimit(providerID, baseURL, entry, modelConfig)
	}
	providerCompatibility := object(entry["compatibility"])
	modelCompatibility := object(modelConfig["compatibility"])
	opts.ReasoningField = firstNonempty(text(modelCompatibility["reasoningField"]), text(providerCompatibility["reasoningField"]))
	requireReasoning, modelOverride := modelCompatibility["requireReasoning"].(bool)
	if !modelOverride {
		requireReasoning, _ = providerCompatibility["requireReasoning"].(bool)
	}
	opts.RequireReasoning = requireReasoning
	return openai.New(opts)
}

func compatibleCompletionLimit(providerID, baseURL string, provider, model map[string]any) bool {
	switch firstNonempty(text(object(model["compatibility"])["maxTokensField"]),
		text(object(provider["compatibility"])["maxTokensField"])) {
	case "max_tokens":
		return false
	case "max_completion_tokens":
		return true
	}
	// Match OpenCode 2.4.5's Chat Completions exceptions for hosts that still require max_tokens.
	switch strings.ToLower(providerID) {
	case "deepseek", "moonshotai", "togetherai", "zai", "zai-coding-plan", "zhipuai", "zhipuai-coding-plan",
		"nvidia", "cerebras", "chutes", "cloudflare-ai-gateway", "cloudflare-workers-ai":
		return false
	}
	baseURL = strings.ToLower(baseURL)
	for _, endpoint := range []string{"deepseek.com", "api.moonshot.ai", "api.together.", "api.z.ai", "open.bigmodel.cn",
		"integrate.api.nvidia.com", "cerebras.ai", "llm.chutes.ai", "gateway.ai.cloudflare.com", "api.cloudflare.com"} {
		if strings.Contains(baseURL, endpoint) {
			return false
		}
	}
	return true
}

func addModelHeaders(headers map[string]string, items map[string]any) {
	for key, value := range items {
		if value, ok := value.(string); ok {
			headers[strings.ToLower(key)] = value
		}
	}
}

func usesResponsesSocket(client llm.Provider, providerID string, entry map[string]any) bool {
	if _, ok := client.(*openai.ResponsesClient); !ok {
		return false
	}
	transport := firstNonempty(text(object(entry["settings"])["transport"]), text(object(entry["options"])["transport"]))
	return transport == "websocket" || (transport == "" && providerID == "openai")
}

// ValidBaseURL checks the API root accepted for a configured model or request hook.
func ValidBaseURL(baseURL string) bool {
	parsed, err := url.Parse(baseURL)
	return err == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https") &&
		parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
}

func languagePackage(entry, modelConfig map[string]any, provider catalog.Provider) string {
	return firstNonempty(text(modelConfig["package"]), text(entry["package"]), text(entry["npm"]), provider.NPM)
}

func configuredBaseURL(entry map[string]any) string {
	return firstNonempty(text(object(entry["settings"])["baseURL"]), text(object(entry["options"])["baseURL"]), text(entry["api"]))
}

func isAnthropic(provider, providerPackage string) bool {
	if providerPackage != "" {
		return strings.Contains(providerPackage, "anthropic") && !strings.Contains(providerPackage, "bedrock") && !strings.Contains(providerPackage, "vertex")
	}
	return provider == "anthropic"
}

func builtinBaseURL(provider string) string {
	switch provider {
	case "anthropic":
		return "https://api.anthropic.com/v1"
	case "google":
		return "https://generativelanguage.googleapis.com/v1beta/openai"
	case "openai":
		return "https://api.openai.com/v1"
	case "xai":
		return "https://api.x.ai/v1"
	default:
		return ""
	}
}

func builtinEnv(provider string) []string {
	switch provider {
	case "anthropic":
		return []string{"ANTHROPIC_API_KEY"}
	case "google":
		return []string{"GOOGLE_GENERATIVE_AI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"}
	case "openai":
		return []string{"OPENAI_API_KEY"}
	case "xai":
		return []string{"XAI_API_KEY"}
	default:
		return nil
	}
}

func storedAPIKey(records map[string]credstore.Record, providerID string) string {
	var record struct{ Type, Key string }
	if err := json.Unmarshal(records[strings.TrimRight(providerID, "/")], &record); err == nil && record.Type == "api" {
		return record.Key
	}
	return ""
}

func withModelConfig(model catalog.Model, id string, entry map[string]any) catalog.Model {
	model.ID = id
	model.Name = firstNonempty(text(entry["name"]), model.Name, id)
	capabilities := object(entry["capabilities"])
	if tools, ok := capabilities["tools"].(bool); ok {
		model.ToolCall = tools
	}
	if reasoning, ok := object(capabilities["reasoning"])["supported"].(bool); ok {
		model.Reasoning = reasoning
	}
	if temperature, ok := capabilities["temperature"].(bool); ok {
		model.Temperature = temperature
	}
	if input, output := stringList(capabilities["input"]), stringList(capabilities["output"]); input != nil || output != nil {
		var modalities catalog.Modalities
		if model.Modalities != nil {
			modalities = *model.Modalities
		}
		if input != nil {
			modalities.Input = input
			model.Attachment = slices.Contains(input, "image") || slices.Contains(input, "pdf")
		}
		if output != nil {
			modalities.Output = output
		}
		model.Modalities = &modalities
	}
	limit := object(entry["limit"])
	if context, ok := limit["context"].(float64); ok {
		model.Limit.Context = int(context)
	}
	if input, ok := limit["input"].(float64); ok {
		model.Limit.Input = int(input)
	}
	if output, ok := limit["output"].(float64); ok {
		model.Limit.Output = int(output)
	}
	if cost := object(entry["cost"]); cost != nil {
		var pricing catalog.Cost
		if model.Cost != nil {
			pricing = *model.Cost
		}
		cache := object(cost["cache"])
		pricing.Input = *firstNumber(cost["input"], pricing.Input)
		pricing.Output = *firstNumber(cost["output"], pricing.Output)
		pricing.CacheRead = *firstNumber(cache["read"], cost["cache_read"], pricing.CacheRead)
		pricing.CacheWrite = *firstNumber(cache["write"], cost["cache_write"], pricing.CacheWrite)
		model.Cost = &pricing
	}
	return model
}

func object(value any) map[string]any {
	result, _ := value.(map[string]any)
	return result
}

func list(value any) []any {
	result, _ := value.([]any)
	return result
}

func text(value any) string {
	result, _ := value.(string)
	return result
}

func boolean(value any) bool {
	result, _ := value.(bool)
	return result
}

func stringList(value any) []string {
	items := list(value)
	if items == nil {
		return nil
	}
	result := make([]string, 0, len(items))
	for _, item := range items {
		if value, ok := item.(string); ok {
			result = append(result, value)
		}
	}
	return result
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func firstEnv(names []string) string {
	for _, name := range names {
		if value := os.Getenv(name); value != "" {
			return value
		}
	}
	return ""
}

func firstNumber(values ...any) *float64 {
	for _, value := range values {
		switch number := value.(type) {
		case float64:
			return &number
		case *float64:
			if number != nil {
				return number
			}
		}
	}
	return nil
}
