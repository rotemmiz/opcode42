package v2provider

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/rotemmiz/opcode42/internal/credential"
	"github.com/rotemmiz/opcode42/internal/engine/catalog"
	"github.com/rotemmiz/opcode42/internal/oauth"
)

const codexBaseURL = "https://chatgpt.com/backend-api/codex"

// codexCatalogJSON is the chat inventory captured from OpenCode 2.4.5 with a
// selected Codex OAuth credential and the bundled models.dev snapshot.
//
//go:embed codex_catalog.json
var codexCatalogJSON []byte

type codexModel struct {
	catalog.Model
	WireID        string   `json:"modelID"`
	ServiceTier   string   `json:"serviceTier"`
	Efforts       []string `json:"efforts"`
	Freeform      []string `json:"freeform"`
	EffortUpdates bool     `json:"effortUpdates"`
}

type codexCatalog struct {
	order  []string
	models map[string]catalog.Model
	config map[string]map[string]any
}

var codexModels = sync.OnceValue(func() codexCatalog {
	var rows []codexModel
	if err := json.Unmarshal(codexCatalogJSON, &rows); err != nil {
		panic(err)
	}
	out := codexCatalog{order: make([]string, 0, len(rows)), models: make(map[string]catalog.Model, len(rows)),
		config: make(map[string]map[string]any, len(rows))}
	for _, row := range rows {
		out.order = append(out.order, row.ID)
		out.models[row.ID] = row.Model
		entry := map[string]any{
			"type":         "chat",
			"capabilities": map[string]any{"freeform": row.Freeform, "temperature": row.Temperature},
		}
		if row.WireID != "" {
			entry["modelID"] = row.WireID
		}
		if row.ServiceTier != "" {
			entry["body"] = map[string]any{"service_tier": row.ServiceTier}
		}
		if row.EffortUpdates {
			entry["compatibility"] = map[string]any{"supportsEffortUpdates": true}
		}
		variants := make([]any, 0, len(row.Efforts))
		for _, effort := range row.Efforts {
			variants = append(variants, map[string]any{"id": effort, "settings": map[string]any{
				"reasoningEffort": effort, "reasoningSummary": "auto", "include": []string{"reasoning.encrypted_content"},
			}})
		}
		entry["variants"] = variants
		out.config[row.ID] = entry
	}
	return out
})

func (r *Resolver) codexConnection(ctx context.Context) (*credential.OAuthConnection, error) {
	if r.credentials == nil {
		return nil, nil
	}
	conn, err := r.credentials.SelectedOAuthConnection(ctx, "openai")
	if err != nil || conn == nil || !oauth.IsCodexMethod(conn.MethodID) {
		return nil, err
	}
	return conn, nil
}

func codexHeaders(conn *credential.OAuthConnection) map[string]string {
	headers := map[string]string{"originator": "opencode", "x-codex-beta-features": "remote_compaction_v2"}
	if conn.AccountID != nil {
		headers["chatgpt-account-id"] = *conn.AccountID
	}
	return headers
}

// A configured gateway stays in place. The canonical OpenAI API origin is
// redirected just as it is by OpenCode's Codex model.request hook.
func codexRequestURL(configured string) string {
	parsed, err := url.Parse(configured)
	if configured == "" || (err == nil && parsed.Scheme == "https" && strings.EqualFold(parsed.Hostname(), "api.openai.com") &&
		(parsed.Port() == "" || parsed.Port() == "443")) {
		return codexBaseURL
	}
	return configured
}

func codexAllows(id string, entry map[string]any) bool {
	if disabled, set := entry["disabled"].(bool); set {
		return !disabled
	}
	_, allowed := codexModels().models[id]
	return allowed
}

func codexDefault(entry map[string]any) string {
	for _, id := range codexModels().order {
		if codexAllows(id, object(entry[id])) {
			return id
		}
	}
	return ""
}

func codexModelEntry(id string, entry map[string]any) map[string]any {
	return mergeProviderObject(codexModels().config[id], entry)
}

func codexLimit(model catalog.Model, wireID string) catalog.Model {
	capacity := 500_000
	version, hasVersion := strings.CutPrefix(wireID, "gpt-")
	if hasVersion {
		parts := strings.SplitN(strings.SplitN(version, "-", 2)[0], ".", 2)
		major, _ := strconv.Atoi(parts[0])
		minor := 0
		if len(parts) == 2 {
			minor, _ = strconv.Atoi(parts[1])
		}
		if major < 6 || major == 6 && minor == 0 || strings.Contains(wireID, "-astra") {
			capacity = 272_000
		}
	}
	if input := model.Limit.Input; input > capacity || input == 0 && model.Limit.Context > capacity {
		model.Limit.Input, model.Limit.Context = capacity, capacity+model.Limit.Output
	}
	return model
}
