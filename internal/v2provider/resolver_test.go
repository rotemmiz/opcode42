package v2provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/anthropic"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
)

func TestResolveConfiguredProviderStreamsWithoutCatalog(t *testing.T) {
	dir := isolatedConfig(t)
	const baseURL = "http://127.0.0.1:3000/v1"
	provider := transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.String() != baseURL+"/chat/completions" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer loopback-fixture" {
			t.Errorf("authorization = %q", got)
		}
		if got := req.Header.Get("X-Model-Flavor"); got != "fast" {
			t.Errorf("model flavor = %q", got)
		}
		var body struct {
			Model               string  `json:"model"`
			Stream              bool    `json:"stream"`
			TopP                float64 `json:"top_p"`
			MaxCompletionTokens int     `json:"max_completion_tokens"`
			MaxTokens           *int    `json:"max_tokens"`
			Messages            []struct{ Role, Content string }
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Model != "wire-scripted" || !body.Stream || body.TopP != 0.5 || body.MaxCompletionTokens != 4096 || body.MaxTokens != nil || len(body.Messages) != 2 ||
			body.Messages[0].Role != "system" || body.Messages[0].Content != "Keep replies short." ||
			body.Messages[1].Role != "user" || body.Messages[1].Content != "Hello λ" {
			t.Errorf("unexpected provider body %+v", body)
		}
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"scripted \"}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{\"content\":\"reply\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":8}}\n\n"+
			"data: [DONE]\n\n")
		return w.Result(), nil
	})
	t.Setenv("OPENCODE_CONFIG_CONTENT", fmt.Sprintf(`{
		"default_agent":"builder",
		"agents":{"builder":{"model":{"providerID":"fixture","model":"scripted","variant":"fast"},"system":"Keep replies short."}},
		"providers":{"fixture":{
			"package":"@opencode/ai/providers/openai-compatible",
			"settings":{"baseURL":%q,"apiKey":"loopback-fixture"},
			"models":{"scripted":{
				"modelID":"wire-scripted",
				"capabilities":{"tools":true,"input":["text","image"]},
				"limit":{"output":4096},
				"variants":[
					{"id":"default","body":{"top_p":0.25}},
					{"id":"fast","headers":{"X-Model-Flavor":"fast"},"body":{"top_p":0.5}}
				]
			}}
		}}
	}`, baseURL))
	resolver := New(unusedSource{t: t}, nil)
	selection, err := resolver.Resolve(t.Context(), dir, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if selection.Agent != "builder" || selection.ProviderID != "fixture" || selection.ModelID != "scripted" ||
		selection.Variant != "fast" || selection.WireModelID != "wire-scripted" || selection.Model.Limit.Output != 4096 {
		t.Fatalf("unexpected selection %+v", selection)
	}
	base, err := resolver.Resolve(t.Context(), dir, "", "fixture", "scripted", "default")
	if err != nil || base.Variant != "default" || base.TopP != nil {
		t.Fatalf("base model applied a variant override: %+v, %v", base, err)
	}
	if capability := selection.Provider.Capability(); !capability.ToolCalls || !capability.Vision || !capability.Streaming {
		t.Fatalf("unexpected capabilities %+v", capability)
	}
	client, ok := selection.Provider.(*openai.Client)
	if !ok {
		t.Fatalf("provider type = %T", selection.Provider)
	}
	client.HTTPClient = &http.Client{Transport: provider}
	stream, err := selection.Provider.Stream(t.Context(), &llm.Request{
		Model: selection.WireModelID, SystemPrompts: selection.SystemPrompts, TopP: selection.TopP,
		MaxOutputTokens: selection.Model.Limit.Output,
		Messages:        []llm.ModelMessage{{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Hello λ"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var reply string
	var final llm.Event
	for event := range stream {
		switch event.Type {
		case llm.EventTextDelta:
			reply += event.Text
		case llm.EventStepFinish:
			final = event
		}
	}
	if reply != "scripted reply" || final.Reason != "stop" || final.Usage == nil || final.Usage.Input != 100 || final.Usage.Output != 8 {
		t.Fatalf("reply = %q, final event = %+v", reply, final)
	}
}

func TestCompatibleCompletionLimit(t *testing.T) {
	legacy := map[string]any{"compatibility": map[string]any{"maxTokensField": "max_tokens"}}
	modern := map[string]any{"compatibility": map[string]any{"maxTokensField": "max_completion_tokens"}}
	for _, tt := range []struct {
		name, providerID, baseURL string
		provider, model           map[string]any
		want                      bool
	}{
		{name: "default", providerID: "fixture", want: true},
		{name: "legacy provider", providerID: "DEEPSEEK"},
		{name: "legacy endpoint", providerID: "alias", baseURL: "https://integrate.api.nvidia.com/v1"},
		{name: "provider override", providerID: "fixture", provider: legacy},
		{name: "model override", providerID: "deepseek", provider: legacy, model: modern, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := compatibleCompletionLimit(tt.providerID, tt.baseURL, tt.provider, tt.model); got != tt.want {
				t.Errorf("use max_completion_tokens = %t, want %t", got, tt.want)
			}
		})
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestResolveOpenAIRejectsUnfinishedStream(t *testing.T) {
	dir := isolatedConfig(t)
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{
		"model":"fixture/scripted",
		"providers":{"fixture":{"settings":{"baseURL":"http://127.0.0.1:3000/v1"},"models":{"scripted":{}}}}
	}`)
	selection, err := New(unusedSource{t: t}, nil).Resolve(t.Context(), dir, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	client, ok := selection.Provider.(*openai.Client)
	if !ok {
		t.Fatalf("provider type = %T", selection.Provider)
	}
	client.HTTPClient = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		return w.Result(), nil
	})}
	stream, err := client.Stream(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatal(err)
	}
	var reply, providerError string
	for event := range stream {
		switch event.Type {
		case llm.EventTextDelta:
			reply += event.Text
		case llm.EventProviderError:
			providerError = event.Message
		case llm.EventStepFinish, llm.EventFinish:
			t.Errorf("unexpected finish event after partial reply: %+v", event)
		}
	}
	if reply != "partial" || providerError == "" {
		t.Fatalf("reply = %q, provider error = %q", reply, providerError)
	}
}

func TestResolveProjectDefaultAndExplicitSelection(t *testing.T) {
	dir := isolatedConfig(t)
	data := []byte(`{
		"model":"fixture/provider/default#balanced",
		"providers":{"fixture":{"settings":{"baseURL":"http://127.0.0.1:3000/v1"},"models":{
			"provider/default":{},"selected":{}
		}}}
	}`)
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	resolver := New(unusedSource{t: t}, nil)
	selection, err := resolver.Resolve(t.Context(), dir, "", "", "", "")
	if err != nil || selection.Agent != "build" || selection.ModelID != "provider/default" || selection.Variant != "balanced" {
		t.Fatalf("default selection = %+v, %v", selection, err)
	}
	selection, err = resolver.Resolve(t.Context(), dir, "plan", "fixture", "selected", "fast")
	if err != nil || selection.Agent != "plan" || selection.ModelID != "selected" || selection.Variant != "fast" {
		t.Fatalf("explicit selection = %+v, %v", selection, err)
	}
}

func TestResolveCatalogProviderWithStoredAPIKey(t *testing.T) {
	dir := isolatedConfig(t)
	t.Setenv("OPENCODE_AUTH_CONTENT", `{"anthropic":{"type":"api","key":"stored-key"}}`)
	models := catalog.Catalog{"anthropic": {
		NPM: "@ai-sdk/anthropic", API: "https://catalog.example/v1",
		Models: map[string]catalog.Model{"example": {ToolCall: true}},
	}}
	selection, err := New(catalog.NewStatic(models), nil).Resolve(t.Context(), dir, "", "anthropic", "example", "")
	if err != nil {
		t.Fatal(err)
	}
	client, ok := selection.Provider.(*anthropic.Client)
	if !ok || client.BaseURL != "https://catalog.example" || client.APIKey != "stored-key" || !client.Capability().ToolCalls {
		t.Fatalf("unexpected Anthropic client %+v", client)
	}
	client.HTTPClient = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		return w.Result(), nil
	})}
	stream, err := client.Stream(t.Context(), &llm.Request{})
	if err != nil {
		t.Fatal(err)
	}
	var providerError string
	for event := range stream {
		switch event.Type {
		case llm.EventProviderError:
			providerError = event.Message
		case llm.EventStepFinish, llm.EventFinish:
			t.Errorf("unexpected finish event without message_stop: %+v", event)
		}
	}
	if providerError == "" {
		t.Fatal("expected a provider error without message_stop")
	}
}

type unusedSource struct{ t *testing.T }

func (source unusedSource) Get(context.Context) (catalog.Catalog, error) {
	source.t.Fatal("a fully configured provider should resolve without the catalog")
	return nil, nil
}

func isolatedConfig(t *testing.T) string {
	t.Helper()
	for _, key := range []string{
		"OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR", "OPENCODE_DISABLE_PROJECT_CONFIG",
		"OPENCODE_DISABLE_MODELS_FETCH", "OPENCODE_AUTH_CONTENT", "OPCODE_PROVIDER_BASE_URL", "OPCODE_PROVIDER_API_KEY",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	return t.TempDir()
}
