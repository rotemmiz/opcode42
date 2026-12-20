package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/mcp"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

type codeModeToolCatalog struct {
	definitions []llm.ToolDefinition
	mcp         map[string]mcp.CodeModeToolDef
	effect      map[string]effectPromptTool
	namespaces  map[string]string
	full        bool
}

type codeModeFileChange struct {
	File   string `json:"file"`
	Status string `json:"status"`
	*vcsGitStat
	Patch string `json:"patch,omitempty"`
}

func (step *promptStep) prepareCodeMode(ctx context.Context, agent string, request *llm.Request) error {
	step.codeTools = nil
	runtime := step.turn.runtime
	scope := step.turn.referenceScope
	if runtime.plugins == nil || runtime.plugins.host == nil || runtime.codeModeJobs == nil || scope == nil {
		return nil
	}
	entries := scope.entries.Load()
	if entries == nil {
		return nil
	}
	full := experimentalFlag(*entries, "full_codemode")
	byName := make(map[string]mcp.CodeModeToolDef)
	if step.mcp != nil {
		for _, tool := range step.mcp.manager.CodeModeTools(ctx) {
			byName[tool.Name] = tool
		}
	}
	effect := make(map[string]effectPromptTool)
	for name, tool := range step.effectTools.direct {
		if tool.CodeMode != nil {
			effect[name] = tool
		}
	}
	if (!full && len(byName) == 0 && len(effect) == 0) || !runtime.plugins.host.HasCodeModeWorker() {
		return nil
	}
	decision, _, _, err := runtime.tools.permissions.evaluate(ctx, step.turn.row, permissionInput{
		Action: "execute", Resources: []string{"*"}, Agent: &agent,
	})
	if err != nil || decision.Effect == permissionDeny {
		return err
	}
	catalog := &codeModeToolCatalog{full: full, effect: make(map[string]effectPromptTool), namespaces: step.effectTools.namespaces}
	step.codeTools = catalog
	mcpPaths := make(map[string]bool, len(byName))
	for _, tool := range byName {
		mcpPaths[tool.Path] = true
	}
	direct := request.Tools[:0]
	for _, definition := range request.Tools {
		if full && isSearchTool(definition.Name) {
			continue
		}
		if tool, ok := byName[definition.Name]; ok {
			if catalog.mcp == nil {
				catalog.mcp = make(map[string]mcp.CodeModeToolDef)
			}
			catalog.mcp[tool.Path] = tool
			definition.Name = tool.Path
			catalog.definitions = append(catalog.definitions, definition)
			continue
		}
		if tool, ok := effect[definition.Name]; ok && !mcpPaths[tool.Path] {
			delete(step.effectTools.direct, definition.Name)
			catalog.effect[tool.Path] = tool
			definition = tool.CodeMode.ToolDefinition
			definition.Name = tool.Path
			catalog.definitions = append(catalog.definitions, definition)
			continue
		}
		if full && slices.Contains([]string{"shell", "write", imageToolName, videoToolName}, definition.Name) {
			catalog.definitions = append(catalog.definitions, definition)
		} else {
			direct = append(direct, definition)
		}
	}

	properties := map[string]any{"code": map[string]any{"type": "string", "description": "JavaScript source"}}
	description := "Run a confined JavaScript program. Use search() to discover the tools and their inputs. " +
		"Use await for tool calls and return the result. Each call starts a new program."
	if full {
		properties["background"] = map[string]any{"type": "boolean", "description": "Start the script in the background"}
		properties["timeout"] = map[string]any{"type": "integer", "minimum": 1, "description": "Milliseconds to wait before moving the script to the background (default 120000)"}
		description += " Scripts that move to the background report their result in a later session message."
	}
	request.Tools = append(direct, llm.ToolDefinition{
		Name: "execute", Description: description,
		InputSchema: map[string]any{"type": "object", "required": []string{"code"}, "additionalProperties": false, "properties": properties},
	})
	return nil
}

func (step *promptStep) executeCodeMode(ctx context.Context, agent string, span *assistantSpan) ([]json.RawMessage, map[string]any, error) {
	var input struct {
		Code       *string `json:"code"`
		Background bool    `json:"background"`
		Timeout    *int64  `json:"timeout"`
	}
	decoder := json.NewDecoder(bytes.NewReader(span.State.Input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return nil, nil, shellToolFault("Invalid Code Mode arguments: %v", err)
	}
	if input.Code == nil {
		return nil, nil, shellToolFault("Code Mode source is required")
	}
	if !step.codeTools.full && (input.Timeout != nil || input.Background) {
		return nil, nil, shellToolFault("Code Mode background jobs require full Code Mode")
	}
	timeout := 2 * time.Minute
	if input.Timeout != nil {
		if *input.Timeout <= 0 || *input.Timeout > math.MaxInt64/int64(time.Millisecond) {
			return nil, nil, shellToolFault("Invalid Code Mode timeout")
		}
		timeout = time.Duration(*input.Timeout) * time.Millisecond
	}
	runtime := step.turn.runtime
	decision, err := runtime.tools.permissions.authorize(ctx, step.turn.row.ID, permissionInput{
		Action: "execute", Resources: []string{"*"}, Agent: &agent,
		Source: &permissionSource{Type: "tool", MessageID: step.assistant.ID, ID: span.ID},
	})
	if err != nil {
		return nil, nil, err
	}
	if decision.Effect != permissionAllow {
		return nil, nil, shellToolFault("Code Mode permission denied")
	}
	messageID, callID := step.assistant.ID, span.ID
	scope, definitions := step.mcp, step.codeTools
	if !definitions.full {
		outcome := runCodeMode(ctx, step.turn, scope, messageID, callID, agent, *input.Code, definitions)
		return outcome.content, outcome.metadata, outcome.err
	}
	run, err := runtime.codeModeJobs.start(ctx, step.turn, input.Background, func(ctx context.Context, turn promptExecution) codeModeOutcome {
		return runCodeMode(ctx, turn, scope, messageID, callID, agent, *input.Code, definitions)
	})
	if err != nil {
		return nil, nil, err
	}
	span.State.Metadata = new(map[string]any{"background": true})
	if err := step.emitToolEvent("session.tool.progress", map[string]any{"id": callID, "metadata": *span.State.Metadata}); err != nil {
		runtime.codeModeJobs.stopForeground(run)
		return nil, nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			runtime.codeModeJobs.stopForeground(run)
			return nil, nil, ctx.Err()
		case <-run.detached:
			return codeModeBackgroundResult(run.info.ID, input.Background, timeout)
		case <-run.done:
			if run.backgrounded() {
				return codeModeBackgroundResult(run.info.ID, input.Background, timeout)
			}
			return run.outcome.content, run.outcome.metadata, run.outcome.err
		case <-timer.C:
			if err := runtime.codeModeJobs.detach(ctx, run, step.turn.directory()); err != nil {
				runtime.codeModeJobs.stopForeground(run)
				return nil, nil, err
			}
		}
	}
}

func codeModeBackgroundResult(id string, explicit bool, timeout time.Duration) ([]json.RawMessage, map[string]any, error) {
	text := fmt.Sprintf("Script %s started in the background. Its result will arrive as a <background-result> message, even after you end your turn.", id)
	if !explicit {
		text = fmt.Sprintf("Script %s is still running after %s and moved to the background. Its result will arrive as a <background-result> message, even after you end your turn. Do other work or end your turn; don't poll or run it again.", id, codeModeWaited(timeout))
	}
	content, err := shellTextContent([]string{text})
	return content, map[string]any{"jobID": id, "truncated": false}, err
}

func codeModeWaited(timeout time.Duration) string {
	switch {
	case timeout == time.Minute:
		return "1 minute"
	case timeout%time.Minute == 0:
		return fmt.Sprintf("%d minutes", timeout/time.Minute)
	default:
		return fmt.Sprintf("%g seconds", timeout.Seconds())
	}
}

func runCodeMode(ctx context.Context, turn promptExecution, scope *mcpLocation, messageID, callID, agent, code string, tools *codeModeToolCatalog) codeModeOutcome {
	runtime := turn.runtime
	var outputMu sync.Mutex
	var files []json.RawMessage
	var changes []codeModeFileChange
	patchBudget := 200_000
	turn.codeModeFileChanged = func(change vcsFileDiff) {
		if turn.codeRun != nil && turn.codeRun.backgrounded() {
			return
		}
		outputMu.Lock()
		defer outputMu.Unlock()
		if len(changes) == 50 {
			return
		}
		entry := codeModeFileChange{File: change.File, Status: change.Status}
		// Native write reports the counts and patch for a newly created file.
		if change.Status == "added" && !change.More {
			entry.vcsGitStat = &change.vcsGitStat
			if len(change.Patch) <= patchBudget {
				entry.Patch = change.Patch
				patchBudget -= len(change.Patch)
			}
		}
		changes = append(changes, entry)
	}
	program := pluginbridge.CodeModeProgram{Code: code, Fetch: true, Trace: func(rows []pluginbridge.CodeModeTrace) {
		metadata := map[string]any{"toolCalls": rows}
		outputMu.Lock()
		if len(changes) > 0 {
			metadata["files"] = slices.Clone(changes)
		}
		outputMu.Unlock()
		writer := runtime.writer
		defer writer.lockMutations()()
		if (turn.codeRun != nil && turn.codeRun.backgrounded()) || !turn.current() {
			return
		}
		writer.events.publishVolatile("session.tool.progress", turn.directory(), map[string]any{
			"sessionID": turn.row.ID, "assistantMessageID": messageID, "id": callID,
			"metadata": metadata,
		})
	}}
	if tools.full {
		program.WorkingDirectory = resolveLocationPath(runtime.writer.cwd, turn.directory())
		program.FileAccess = true
	}
	for path, tool := range tools.effect {
		if len(tool.CodeMode.OutputSchema) != 0 {
			if program.ToolOutputs == nil {
				program.ToolOutputs = make(map[string]json.RawMessage)
			}
			program.ToolOutputs[path] = tool.CodeMode.OutputSchema
		}
		for namespace, description := range tools.namespaces {
			if strings.HasPrefix(path, namespace+".") {
				if program.ToolNamespaces == nil {
					program.ToolNamespaces = make(map[string]string)
				}
				program.ToolNamespaces[namespace] = description
			}
		}
	}
	if tools.full && turn.referenceScope != nil {
		if entries := turn.referenceScope.entries.Load(); entries != nil {
			program.MachinePaths = experimentalFlag(*entries, "machines")
		}
	}
	result, err := runtime.plugins.host.RunCodeMode(ctx, program, tools.definitions, func(ctx context.Context, call pluginbridge.CodeModeCall) (any, error) {
		unlock := runtime.writer.lockMutations()
		current := turn.current()
		unlock()
		if !current {
			return nil, context.Canceled
		}
		call.Key = callID
		switch call.Extension {
		case "file":
			return runtime.tools.runCodeModeFile(ctx, turn, messageID, agent, call, program.MachinePaths)
		case "fetch":
			_, err := runtime.tools.authorizeCodeModeFetch(ctx, turn, messageID, agent, call)
			return nil, err
		}
		nested := assistantSpan{ID: callID, Name: call.Name, State: &assistantToolState{Status: "running", Input: call.Input}}
		var value any
		var attachments []json.RawMessage
		var err error
		if tool, ok := tools.mcp[call.Name]; ok {
			nested.Name = tool.Name
			value, attachments, err = codeModeMCPOutput(ctx, turn, scope, messageID, agent, &nested, tool)
		} else if tool, ok := tools.effect[call.Name]; ok {
			result, callErr := tool.execute(ctx, turn, messageID, agent, &nested, true)
			value, attachments = codeModeToolOutput(call.Name, result.Content, result.Metadata, 0)
			if len(result.Output) != 0 {
				value = result.Output
			} else if value == "" {
				value = nil
			}
			err = callErr
		} else {
			started := time.Now()
			content, metadata, callErr := runtime.tools.execute(ctx, turn, scope, messageID, agent, &nested)
			value, attachments = codeModeToolOutput(call.Name, content, metadata, time.Since(started))
			err = callErr
		}
		if err == nil && len(attachments) > 0 {
			outputMu.Lock()
			files = append(files, attachments...)
			outputMu.Unlock()
		}
		return value, err
	})
	if err != nil {
		return codeModeOutcome{err: shellToolFault("Unable to execute Code Mode script: %v", err)}
	}
	text := formatCodeMode(result)
	content, err := shellTextContent([]string{text})
	if result.Trace == nil {
		result.Trace = []pluginbridge.CodeModeTrace{}
	}
	metadata := map[string]any{"toolCalls": result.Trace, "truncated": result.Truncated}
	if len(changes) > 0 {
		metadata["files"] = changes
	}
	if !result.OK {
		metadata["error"] = true
	}
	return codeModeOutcome{content: append(content, files...), metadata: metadata, text: text, err: err}
}

func codeModeMCPOutput(ctx context.Context, turn promptExecution, scope *mcpLocation, messageID, agent string,
	span *assistantSpan, tool mcp.CodeModeToolDef,
) (any, []json.RawMessage, error) {
	result, err := turn.runtime.tools.callMCP(ctx, turn, scope, messageID, agent, span, tool.Path)
	if err != nil {
		return nil, nil, err
	}
	content, err := mcpToolContent(result)
	if err != nil {
		return nil, nil, err
	}
	output, attachments := codeModeToolOutput(tool.Name, content, nil, 0)
	if result.StructuredContent != nil {
		return result.StructuredContent, attachments, nil
	}
	text, _ := output.(string)
	switch {
	case text == "":
		return nil, attachments, nil
	case !tool.HasOutputSchema && (strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[")):
		if json.Valid([]byte(text)) {
			return json.RawMessage(text), attachments, nil
		}
	}
	return text, attachments, nil
}

func codeModeToolOutput(name string, content []json.RawMessage, metadata map[string]any, elapsed time.Duration) (any, []json.RawMessage) {
	var text []string
	var files []json.RawMessage
	for _, item := range content {
		var part struct{ Type, Text string }
		if json.Unmarshal(item, &part) != nil {
			continue
		}
		switch part.Type {
		case "text":
			text = append(text, part.Text)
		case "file":
			files = append(files, item)
		}
	}
	if name == "shell" {
		output := ""
		if len(text) != 0 {
			output = text[0]
		}
		value := map[string]any{"output": output, "exitCode": metadata["exit"], "wallTimeSeconds": elapsed.Seconds()}
		if shell := metadata["shellID"]; shell != nil {
			value["shellID"] = shell
		}
		return value, files
	}
	return strings.Join(text, "\n"), files
}

func formatCodeMode(result pluginbridge.CodeModeResult) string {
	var parts []string
	if result.OK {
		if string(result.Value) != "null" || (len(result.Logs) == 0 && len(result.Warnings) == 0) {
			output := string(result.Value)
			if len(output) != 0 && output[0] == '"' {
				_ = json.Unmarshal(result.Value, &output)
			}
			if output != "" {
				parts = append(parts, output)
			}
		}
	} else {
		lines := []string{result.Error.Message}
		for _, suggestion := range result.Error.Suggestions {
			if !strings.Contains(result.Error.Message, suggestion) {
				lines = append(lines, suggestion)
			}
		}
		parts = append(parts, strings.Join(lines, "\n"))
	}
	if len(result.Warnings) != 0 {
		warnings := []string{"Warnings:"}
		for _, warning := range result.Warnings {
			warnings = append(warnings, fmt.Sprintf("- [%s] %s", warning.Kind, warning.Message))
		}
		parts = append(parts, strings.Join(warnings, "\n"))
	}
	if len(result.Logs) != 0 {
		parts = append(parts, "Logs:\n"+strings.Join(result.Logs, "\n"))
	}
	return strings.Join(parts, "\n\n")
}
