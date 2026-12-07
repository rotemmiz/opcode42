//go:build bench && (darwin || linux)

package bench

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/bench/scripted"
)

const scriptedReadCallID = "call_fixture_read"

type scriptedModelCall struct {
	Prompt         string `json:"prompt"`
	SystemMessages int    `json:"system_messages"`
	SystemBytes    int    `json:"system_content_json_bytes"`
	ToolCount      int    `json:"advertised_tools"`
	ToolResults    int    `json:"tool_results"`
}

func scriptedTurnConfig(w scriptedTurnWorkload, baseURL string) ([]byte, error) {
	model := map[string]any{
		"name": "Scripted", "capabilities": map[string]any{"tools": true, "input": []string{"text"}, "output": []string{"text"}},
		"limit": map[string]int{"context": 32768, "output": 4096},
	}
	provider := map[string]any{
		"package":  "@opencode/ai/providers/openai-compatible",
		"settings": map[string]string{"baseURL": baseURL, "apiKey": "loopback-fixture"},
		"models":   map[string]any{w.Script.Model: model},
	}
	return json.Marshal(map[string]any{
		"model":     w.ProviderID + "/" + w.Script.Model,
		"providers": map[string]any{w.ProviderID: provider},
	})
}

func buildScriptedTurnModel(w scriptedTurnWorkload, project string) (*scripted.Model, error) {
	fixture := w.ReadFixture
	if fixture == nil {
		return scripted.New(w.Script)
	}
	if !filepath.IsLocal(fixture.File) || filepath.Base(fixture.File) != fixture.File || fixture.File == "." {
		return nil, fmt.Errorf("read fixture requires a file name inside the project")
	}
	root, err := filepath.EvalSymlinks(project)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, fixture.File)
	if err := os.WriteFile(path, []byte(fixture.Value+"\n"), 0o600); err != nil {
		return nil, err
	}
	arguments, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		return nil, err
	}
	first := scripted.Script{
		Model: w.Script.Model, FinishReason: "tool_calls", InputTokens: 100, OutputTokens: 20,
		Chunks: []scripted.Chunk{{Delta: map[string]any{
			"tool_calls": []any{map[string]any{
				"index": 0, "id": scriptedReadCallID, "type": "function",
				"function": map[string]string{"name": "read", "arguments": string(arguments)},
			}},
		}}},
	}
	return scripted.NewToolRoundTrip(first, w.Script, scriptedReadCallID, fixture.Value)
}

func verifyScriptedModelCall(request scripted.Request, w scriptedTurnWorkload, prompt string, followUp bool, workspace string) (scriptedModelCall, error) {
	call := scriptedModelCall{Prompt: prompt, ToolCount: len(request.Tools)}
	if w.ReadFixture != nil {
		readOffered := false
		for _, tool := range request.Tools {
			if tool.Function.Name != "read" {
				continue
			}
			var schema struct {
				Required []string `json:"required"`
			}
			if err := json.Unmarshal(tool.Function.Parameters, &schema); err != nil || !slices.Contains(schema.Required, "path") {
				return call, fmt.Errorf("read tool schema does not require path")
			}
			readOffered = true
		}
		if !readOffered {
			return call, fmt.Errorf("the model was not offered the read tool")
		}
	}
	var users, assistants int
	for _, msg := range request.Messages {
		switch msg.Role {
		case "system":
			call.SystemMessages++
			call.SystemBytes += len(msg.Content)
		case "user":
			users++
			var text string
			if err := json.Unmarshal(msg.Content, &text); err != nil {
				var parts []scriptedHistoryPart
				if err := json.Unmarshal(msg.Content, &parts); err != nil || len(parts) != 1 || parts[0].Type != "text" {
					return call, fmt.Errorf("unexpected user content: %s", msg.Content)
				}
				text = parts[0].Text
			}
			if text != prompt {
				return call, fmt.Errorf("expected prompt %q, got %q", prompt, text)
			}
		case "assistant":
			assistants++
			if !followUp || len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != scriptedReadCallID ||
				msg.ToolCalls[0].Function.Name != "read" {
				return call, fmt.Errorf("unexpected assistant tool call in follow-up context")
			}
			var arguments map[string]json.RawMessage
			var targetFile string
			if json.Unmarshal([]byte(msg.ToolCalls[0].Function.Arguments), &arguments) != nil ||
				json.Unmarshal(arguments["path"], &targetFile) != nil || w.ReadFixture == nil || targetFile != filepath.Join(workspace, w.ReadFixture.File) {
				return call, fmt.Errorf("follow-up history lost the read tool's file argument")
			}
		case "tool":
			call.ToolResults++
			if msg.ToolCallID != scriptedReadCallID || w.ReadFixture == nil ||
				!strings.Contains(string(msg.Content), w.ReadFixture.Value) {
				return call, fmt.Errorf("unexpected tool result in the model request")
			}
		default:
			return call, fmt.Errorf("unexpected role %q in scripted turn", msg.Role)
		}
	}
	if users != 1 || request.Model != w.Script.Model || !request.Stream {
		return call, fmt.Errorf("expected one user message and streaming model %q", w.Script.Model)
	}
	if followUp && (assistants != 1 || call.ToolResults != 1) ||
		!followUp && (assistants != 0 || call.ToolResults != 0) {
		return call, fmt.Errorf("unexpected follow-up context: assistant messages=%d tool results=%d", assistants, call.ToolResults)
	}
	return call, nil
}
