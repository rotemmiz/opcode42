package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/pty"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

const (
	defaultShellToolTimeout = 2 * time.Minute
	shellToolOutputLimit    = 50 * 1024
	shellNotificationLines  = 2000
)

type promptTools struct {
	shells      *v2shell.Manager
	permissions *permissionRuntime
	mcp         *nativeMCP
}

type shellToolInput struct {
	Command    string `json:"command"`
	Workdir    string `json:"workdir"`
	Timeout    *int64 `json:"timeout"`
	Background bool   `json:"background"`
}

func (tools *promptTools) definitions(ctx context.Context, scope *mcpLocation) []llm.ToolDefinition {
	definitions := []llm.ToolDefinition{}
	if tools.shells != nil {
		definitions = nativeToolDefinitions()
	}
	if scope != nil {
		for _, def := range scope.manager.Tools(ctx) {
			definitions = append(definitions, llm.ToolDefinition{Name: def.Name, Description: def.Description, InputSchema: def.InputSchema})
		}
	}
	return definitions
}

func nativeToolDefinitions() []llm.ToolDefinition {
	return []llm.ToolDefinition{{
		Name: "shell",
		Description: "Run a shell command in the workspace. The default timeout is 120000 milliseconds. " +
			"A foreground command that reaches its timeout moves to the background.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":    map[string]any{"type": "string"},
				"workdir":    map[string]any{"type": "string"},
				"timeout":    map[string]any{"type": "integer", "minimum": 0},
				"background": map[string]any{"type": "boolean"},
			},
			"required": []string{"command"}, "additionalProperties": false,
		},
	}, writeToolDefinition()}
}

func (tools *promptTools) execute(ctx context.Context, turn promptExecution, scope *mcpLocation, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	if span.Name == "write" && tools.shells != nil {
		return tools.writeFile(ctx, turn, messageID, agent, span)
	}
	if span.Name != "shell" || tools.shells == nil {
		return tools.executeMCP(ctx, turn, scope, messageID, agent, span)
	}
	var input shellToolInput
	if err := json.Unmarshal(span.State.Input, &input); err != nil || input.Command == "" {
		return nil, nil, shellToolFault("A shell command is required")
	}
	timeout := defaultShellToolTimeout
	if input.Timeout != nil {
		if *input.Timeout < 0 || *input.Timeout > math.MaxInt64/int64(time.Millisecond) {
			return nil, nil, shellToolFault("Invalid shell timeout")
		}
		timeout = time.Duration(*input.Timeout) * time.Millisecond
	}
	directory := resolveLocationPath(turn.runtime.writer.cwd, turn.directory())
	cwd := input.Workdir
	if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(directory, cwd)
	}
	cwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, nil, shellToolFault("Resolve shell working directory: %v", err)
	}
	cfg, err := config.LoadV2(directory)
	if err != nil {
		return nil, nil, err
	}
	preferred, _ := cfg["shell"].(string)
	shell := pty.ResolveNativeShell(preferred, true)
	resources, save, external, err := deriveShellPermissions(input.Command, directory, cwd, shell)
	if err != nil {
		return nil, nil, shellToolFault("Cannot authorize shell command: %v", err)
	}
	source := &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}
	if len(external) != 0 {
		if err := tools.authorizeShell(ctx, turn.row.ID, "external_directory", external, external, source, &agent); err != nil {
			return nil, nil, err
		}
	}
	if err := tools.authorizeShell(ctx, turn.row.ID, "shell", resources, save, source, &agent); err != nil {
		return nil, nil, err
	}
	options := v2shell.StartOptions{
		Location: turn.directory(), Cwd: cwd, Command: input.Command, Shell: shell, SessionID: turn.row.ID,
		Metadata: map[string]any{"sessionID": turn.row.ID, "callID": span.ID},
		Tool: &v2shell.ToolShellOwner{
			Slug: turn.row.Slug, Created: turn.row.Time.Created, NotificationID: id.Ascending(id.Message),
			AssistantID: messageID, CallID: span.ID, RestartID: turn.claimID,
		},
	}
	if input.Background {
		options.Timeout = timeout
		options.Metadata["background"] = true
	}
	observing, stopWait := context.WithCancel(ctx)
	defer stopWait()
	job := &toolShellJob{owner: turn.row, directory: turn.directory(), stopWait: stopWait}
	process, err := tools.startShell(ctx, turn, messageID, span, options, job, input.Background)
	if err != nil {
		return nil, nil, err
	}
	if input.Background {
		return backgroundShellResult(process.Info(), 0)
	}
	waitCtx, cancel := context.WithTimeout(observing, timeout)
	info, waitErr := process.Wait(waitCtx)
	cancel()
	if turn.shuttingDown(ctx) && process.HandingOff() {
		return nil, nil, errShellHandoff
	}
	timedOut := ctx.Err() == nil && errors.Is(waitErr, context.DeadlineExceeded)
	backgrounded, cancelled, err := turn.runtime.finishShellObservation(ctx, job, timedOut)
	if err != nil {
		return nil, nil, err
	}
	if cancelled {
		return nil, nil, errShellJobCancelled
	}
	if backgrounded {
		elapsed := time.Duration(0)
		if timedOut {
			elapsed = timeout
		}
		return backgroundShellResult(process.Info(), elapsed)
	}
	// User cancellation stops the process. Exceeding the model's foreground
	// observation timeout leaves it running and publishes a scoped handle.
	if ctx.Err() != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, err := tools.shells.Remove(cleanup, options.Location, process.Info().ID)
		return nil, nil, errors.Join(ctx.Err(), err)
	}
	if waitErr != nil && info.LostReason == "" {
		return nil, nil, waitErr
	}
	page, err := process.ReadOutput(0, shellToolOutputLimit)
	if err != nil {
		return nil, nil, err
	}
	lines := []string{page.Output}
	metadata := map[string]any{"status": "completed", "truncated": page.Cursor < page.Size}
	if page.Cursor < page.Size {
		metadata["shellID"] = info.ID
		lines = append(lines, "Full shell output retained at: "+info.File)
	}
	if info.LostReason != "" {
		if page.Output == "" {
			lines[0] = "(no output)"
		}
		lines = append(lines, info.LostReason)
		metadata["killed"] = true
	}
	if info.Exit != nil {
		metadata["exit"] = *info.Exit
		if *info.Exit != 0 {
			lines = append(lines, fmt.Sprintf("Exit code: %d", *info.Exit))
		}
	}
	if info.Signal != "" {
		metadata["signal"] = info.Signal
		lines = append(lines, "Signal: "+info.Signal)
	}
	content, err := shellTextContent(lines)
	return content, metadata, err
}

func (tools *promptTools) authorizeShell(ctx context.Context, sessionID, action string, resources, save []string, source *permissionSource, agent *string) error {
	decision, err := tools.permissions.authorize(ctx, sessionID, permissionInput{
		Action: action, Resources: resources, Save: &save, Source: source, Agent: agent,
	})
	if err != nil {
		return err
	}
	if decision.Effect == permissionAllow {
		return nil
	}
	message := decision.Message
	if message == "" {
		message = "Shell permission denied"
	}
	return shellToolFault("%s", message)
}

func (tools *promptTools) startShell(ctx context.Context, turn promptExecution, messageID string, span *assistantSpan,
	options v2shell.StartOptions, job *toolShellJob, background bool,
) (*v2shell.Process, error) {
	writer := turn.runtime.writer
	defer writer.lockMutations()()
	if !turn.current() {
		return nil, session.ErrNotFound
	}
	process, err := tools.shells.Start(ctx, options, func(info v2shell.Info) {
		writer.events.publishVolatile("shell.created", turn.directory(), map[string]any{"info": info})
		metadata := map[string]any{"shellID": info.ID}
		span.State.Metadata = &metadata
		writer.events.publishVolatile("session.tool.progress", turn.directory(), map[string]any{
			"sessionID": turn.row.ID, "assistantMessageID": messageID, "id": span.ID, "metadata": metadata,
		})
	})
	if err != nil {
		return nil, err
	}
	job.process = process
	turn.runtime.shellJobs[process.Info().ID] = job
	if background {
		if err := turn.runtime.detachToolShell(ctx, job); err != nil {
			return nil, err
		}
	}
	return process, nil
}

func shellToolFault(format string, args ...any) promptFault {
	return promptFault{Type: "tool.execution", Message: fmt.Sprintf(format, args...)}
}

func backgroundShellResult(info v2shell.Info, timeout time.Duration) ([]json.RawMessage, map[string]any, error) {
	text := fmt.Sprintf("Command moved to the background (shell ID: %s).", info.ID)
	metadata := map[string]any{"status": "running", "truncated": false, "shellID": info.ID}
	if info.PID != 0 {
		text += fmt.Sprintf("\nPID: %d", info.PID)
		metadata["pid"] = info.PID
	}
	text += "\nOutput is streaming to: " + info.File
	if timeout > 0 {
		text += fmt.Sprintf("\n\nThe command reached its %s timeout and is still running in the background.", timeout)
	}
	content, err := shellTextContent([]string{text, "Continue with other work. The session will receive a completion notice when this command finishes."})
	return content, metadata, err
}

func shellTextContent(lines []string) ([]json.RawMessage, error) {
	content := make([]json.RawMessage, 0, len(lines))
	for _, line := range lines {
		part, err := json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{"text", line})
		if err != nil {
			return nil, err
		}
		content = append(content, part)
	}
	return content, nil
}
