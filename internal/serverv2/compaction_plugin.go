package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type compactionPluginResult struct {
	Summary  string          `json:"summary"`
	Native   json.RawMessage `json:"native,omitempty"`
	Metadata map[string]any  `json:"metadata,omitempty"`
	Tokens   *session.Tokens `json:"tokens,omitempty"`
}

type compactionPluginEvent struct {
	SessionID string                    `json:"sessionID"`
	Model     *writeModel               `json:"model"`
	Agent     string                    `json:"agent"`
	System    []compactionSystemPart    `json:"system"`
	Messages  json.RawMessage           `json:"messages"`
	Options   json.RawMessage           `json:"options"`
	Tools     map[string]compactionTool `json:"tools"`
	Result    *compactionPluginResult   `json:"result,omitempty"`
}

type compactionSystemPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type compactionTool struct {
	Description string         `json:"description"`
	Input       map[string]any `json:"input"`
}

func (turn promptExecution) compactionTools(ctx context.Context, selected v2provider.Selection) ([]llm.ToolDefinition, error) {
	tools := turn.runtime.tools
	if tools == nil || !selected.Provider.Capability().ToolCalls {
		return nil, nil
	}
	var scope *mcpLocation
	if tools.mcp != nil {
		var err error
		scope, err = tools.mcp.forStep(ctx, turn.directory())
		if err != nil {
			return nil, err
		}
	}
	return tools.definitions(ctx, scope), nil
}

func (turn promptExecution) applyCompactionHooks(ctx context.Context, selected v2provider.Selection,
	request *llm.Request, window transcript.ContextWindow, buffer any) (*compactionPluginResult, error) {
	routes := turn.runtime.plugins
	if routes == nil || routes.host == nil {
		return nil, nil
	}
	plugins, err := routes.host.Load(ctx, turn.directory(), routes.callbacks(turn.directory()))
	if err != nil {
		return nil, err
	}
	const method = "session.hook.compaction"
	hooks := slices.DeleteFunc(slices.Clone(plugins), func(plugin *pluginbridge.V2Plugin) bool {
		_, found := plugin.Methods()[method]
		return !found
	})
	if len(hooks) == 0 {
		return nil, nil
	}
	tools := request.Tools
	if tools == nil {
		tools, err = turn.compactionTools(ctx, selected)
		if err != nil {
			return nil, err
		}
	}
	limit := summaryOutputLimit(selected.Model.Limit.Output)
	if contextLimit := selected.Model.Limit.Context; contextLimit > 0 {
		ceiling, _ := compactionBudget(selected.Model.Limit, buffer)
		limit = min(limit, max(1024, contextLimit-ceiling))
	}
	options, _ := json.Marshal(map[string]int{"maxTokens": limit})
	metadata := make(map[string]json.RawMessage)
	for _, entry := range window.Entries {
		var row struct{ Metadata json.RawMessage }
		if json.Unmarshal(entry.Native, &row) == nil && len(row.Metadata) != 0 {
			metadata[entry.ID] = row.Metadata
		}
	}
	messages, err := transcript.EncodeModelMessages(request.Messages, metadata)
	if err != nil {
		return nil, err
	}
	event := compactionPluginEvent{
		SessionID: turn.row.ID, Model: compactionModel(selected), Agent: selected.Agent,
		System: make([]compactionSystemPart, 0, len(request.SystemPrompts)), Messages: messages,
		Options: options, Tools: make(map[string]compactionTool, len(tools)),
	}
	for _, text := range request.SystemPrompts {
		event.System = append(event.System, compactionSystemPart{Type: "text", Text: text})
	}
	for _, tool := range tools {
		event.Tools[tool.Name] = compactionTool{Description: tool.Description, Input: tool.InputSchema}
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	wire := json.RawMessage(encoded)
	for _, plugin := range hooks {
		out, err := plugin.Call(ctx, method, wire)
		if err != nil {
			return nil, fmt.Errorf("compaction hook: %w", err)
		}
		wire = out
	}
	event = compactionPluginEvent{}
	if err := json.Unmarshal(wire, &event); err != nil {
		return nil, err
	}
	if event.Result != nil {
		return event.Result, nil
	}
	if !bytes.Equal(messages, event.Messages) {
		request.Messages, err = transcript.DecodeModelMessages(event.Messages, selected.ProviderID)
		if err != nil {
			return nil, err
		}
	}
	request.SystemPrompts = make([]string, 0, len(event.System))
	for _, part := range event.System {
		request.SystemPrompts = append(request.SystemPrompts, part.Text)
	}
	request.Tools = nil
	for _, tool := range tools {
		if edited, ok := event.Tools[tool.Name]; ok {
			tool.Description, tool.InputSchema = edited.Description, edited.Input
			request.Tools = append(request.Tools, tool)
		}
	}
	return nil, applyCompactionOptions(request, event.Options, limit)
}

func applyCompactionOptions(request *llm.Request, raw json.RawMessage, defaultLimit int) error {
	var options struct {
		MaxTokens   *int
		Temperature *float64
		TopP        *float64
		TopK        *int
	}
	if err := json.Unmarshal(raw, &options); err != nil {
		return err
	}
	if options.MaxTokens == nil {
		request.MaxOutputTokens = 0
	} else if *options.MaxTokens != defaultLimit {
		request.MaxOutputTokens = max(0, *options.MaxTokens)
	}
	if options.Temperature != nil {
		request.Temperature = options.Temperature
	}
	if options.TopP != nil {
		request.TopP = options.TopP
	}
	request.TopK = options.TopK
	if err := json.Unmarshal(raw, &request.ProviderOptions); err != nil {
		return err
	}
	for _, key := range []string{"maxTokens", "temperature", "topP", "topK"} {
		delete(request.ProviderOptions, key)
	}
	return nil
}
