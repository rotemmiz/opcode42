package pluginbridge

import (
	"context"
	"encoding/json"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

const (
	v2EffectToolCatalog = "tool.effect.catalog"
	v2EffectToolExecute = "tool.effect.execute"
)

// V2EffectTool describes a tool contributed in the worker's location.
type V2EffectTool struct {
	Name       string             `json:"name"`
	Path       string             `json:"path"`
	Permission string             `json:"permission"`
	Direct     llm.ToolDefinition `json:"direct"`
	CodeMode   *V2EffectCodeTool  `json:"codemode"`
}

// V2EffectCodeTool carries the Code Mode signature for a contribution.
type V2EffectCodeTool struct {
	llm.ToolDefinition
	OutputSchema json.RawMessage `json:"outputSchema"`
}

// V2EffectToolCatalog identifies a live revision of a worker's contributions.
type V2EffectToolCatalog struct {
	Revision   int64             `json:"revision"`
	Tools      []V2EffectTool    `json:"tools"`
	Namespaces map[string]string `json:"namespaces"`
}

// EffectTools reads the worker's current tool registrations.
func (plugin *V2Plugin) EffectTools(ctx context.Context) (V2EffectToolCatalog, error) {
	var catalog V2EffectToolCatalog
	if _, ok := plugin.Methods()[v2EffectToolCatalog]; !ok {
		return catalog, nil
	}
	raw, err := plugin.Call(ctx, v2EffectToolCatalog, nil)
	if err != nil {
		return catalog, err
	}
	err = json.Unmarshal(raw, &catalog)
	return catalog, err
}

// V2EffectToolContext describes the turn that owns an invocation.
type V2EffectToolContext struct {
	SessionID string `json:"sessionID"`
	Agent     string `json:"agent"`
	MessageID string `json:"messageID"`
	ID        string `json:"id"`
	CodeMode  bool   `json:"codemode,omitempty"`
}

// V2EffectToolResult carries model-facing content and optional typed output.
type V2EffectToolResult struct {
	Output   json.RawMessage   `json:"output"`
	Content  []json.RawMessage `json:"content"`
	Metadata map[string]any    `json:"metadata"`
}

// CallEffectTool invokes a tool for the caller's lifetime and catalog revision.
func (plugin *V2Plugin) CallEffectTool(ctx context.Context, name string, revision int64, input json.RawMessage,
	owner V2EffectToolContext,
) (V2EffectToolResult, error) {
	var result V2EffectToolResult
	if !plugin.running() {
		return result, errClosed
	}
	raw, err := plugin.peer.call(ctx, v2EffectToolExecute, struct {
		Name     string              `json:"name"`
		Revision int64               `json:"revision"`
		Input    json.RawMessage     `json:"input"`
		Context  V2EffectToolContext `json:"context"`
	}{name, revision, input, owner})
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(raw, &result)
	return result, err
}
