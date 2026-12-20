package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

// CodeModeCall identifies a tool from the script's inventory and its VM call key.
type CodeModeCall struct {
	Name      string          `json:"name"`
	Key       string          `json:"key"`
	Input     json.RawMessage `json:"input"`
	Extension string          `json:"-"`
}

// CodeModeDiagnostic is a program failure or warning from the pinned interpreter.
type CodeModeDiagnostic struct {
	Kind        string   `json:"kind"`
	Message     string   `json:"message"`
	Suggestions []string `json:"suggestions"`
}

// CodeModeTrace is the display row for a tool or extension call in the script.
type CodeModeTrace struct {
	Tool   string          `json:"tool"`
	Status string          `json:"status"`
	Input  json.RawMessage `json:"input,omitempty"`
}

// CodeModeResult holds a plain-data value and the interpreter's execution report.
type CodeModeResult struct {
	OK        bool                 `json:"ok"`
	Value     json.RawMessage      `json:"value"`
	Error     *CodeModeDiagnostic  `json:"error"`
	Warnings  []CodeModeDiagnostic `json:"warnings"`
	Logs      []string             `json:"logs"`
	Truncated bool                 `json:"truncated"`
	Trace     []CodeModeTrace      `json:"trace"`
	ToolCalls []struct {
		Name string `json:"name"`
	} `json:"toolCalls"`
}

// CodeModeScan reports the statically declared capabilities before a script runs.
type CodeModeScan struct {
	Tools           []string            `json:"tools"`
	Globals         []string            `json:"globals"`
	Modules         []string            `json:"modules"`
	FilePermissions []string            `json:"filePermissions"`
	Error           *CodeModeDiagnostic `json:"error"`
}

// CodeModeProgram carries JSON inputs and an optional output budget for one run.
type CodeModeProgram struct {
	Code             string                     `json:"code"`
	Bindings         map[string]any             `json:"bindings,omitempty"`
	MaxOutputBytes   int                        `json:"maxOutputBytes,omitempty"`
	WorkingDirectory string                     `json:"workingDirectory,omitempty"`
	FileAccess       bool                       `json:"fileAccess,omitempty"`
	MachinePaths     bool                       `json:"machinePaths,omitempty"`
	Fetch            bool                       `json:"fetch,omitempty"`
	ToolNamespaces   map[string]string          `json:"toolNamespaces,omitempty"`
	ToolOutputs      map[string]json.RawMessage `json:"toolOutputs,omitempty"`
	Trace            func([]CodeModeTrace)      `json:"-"`
}

// ScanCodeMode compiles and inspects a program without exposing any host callbacks.
func (host *V2Host) ScanCodeMode(ctx context.Context, code string) (CodeModeScan, error) {
	var scan CodeModeScan
	err := host.codeModeRPC(ctx, "codemode.scan", CodeModeProgram{Code: code}, nil, &scan)
	return scan, err
}

// HasCodeModeWorker reports whether the configured worker can be started on this daemon.
func (host *V2Host) HasCodeModeWorker() bool {
	info, err := os.Stat(host.script)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	_, err = exec.LookPath(host.runtime)
	return err == nil
}

// RunCodeMode runs one confined script. The callback is the only path from the
// VM to the daemon and must apply the owning session's tool permissions.
func (host *V2Host) RunCodeMode(ctx context.Context, program CodeModeProgram, tools []llm.ToolDefinition,
	invoke func(context.Context, CodeModeCall) (any, error),
) (CodeModeResult, error) {
	var result CodeModeResult
	allowed := make(map[string]bool, len(tools))
	for _, tool := range tools {
		if tool.Name == "" || allowed[tool.Name] {
			return result, fmt.Errorf("invalid Code Mode tool name %q", tool.Name)
		}
		allowed[tool.Name] = true
	}
	callback := func(ctx context.Context, method string, payload json.RawMessage) (any, error) {
		var extension string
		switch {
		case method == "codemode.trace" && program.Trace != nil:
			var rows []CodeModeTrace
			if err := json.Unmarshal(payload, &rows); err != nil {
				return nil, err
			}
			program.Trace(rows)
			return nil, nil
		case method == "codemode.tool":
		case method == "codemode.file" && program.FileAccess:
			extension = "file"
		case method == "codemode.fetch" && program.Fetch:
			extension = "fetch"
		default:
			return nil, fmt.Errorf("unsupported Code Mode callback %q", method)
		}
		var call CodeModeCall
		if err := json.Unmarshal(payload, &call); err != nil {
			return nil, err
		}
		call.Extension = extension
		if invoke == nil || extension == "" && !allowed[call.Name] {
			return nil, fmt.Errorf("unavailable Code Mode tool %q", call.Name)
		}
		return invoke(ctx, call)
	}
	request := struct {
		CodeModeProgram
		Trace bool                 `json:"trace,omitempty"`
		Tools []llm.ToolDefinition `json:"tools"`
	}{program, program.Trace != nil, tools}
	if err := host.codeModeRPC(ctx, "codemode.run", request, callback, &result); err != nil {
		return result, err
	}
	if (!result.OK && result.Error == nil) || (result.OK && result.Value == nil) {
		return result, errors.New("invalid Code Mode worker result")
	}
	return result, nil
}

func (host *V2Host) codeModeRPC(ctx context.Context, method string, request any,
	callback func(context.Context, string, json.RawMessage) (any, error), result any,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(host.ctx, cancel)
	defer stop()
	command, err := host.workerCommand(ctx, filepath.Dir(host.script), []string{"--no-env-file"}, "--framed", "--codemode")
	if err != nil {
		return err
	}
	// The interpreter worker never needs the daemon's environment or credentials.
	command.Env = []string{}
	var mu sync.Mutex
	var callbacks sync.WaitGroup
	closing := false
	worker, err := startV2Worker(ctx, command, func(_ context.Context, ctx context.Context, method string, payload json.RawMessage) (any, error) {
		if callback == nil {
			return nil, fmt.Errorf("unsupported Code Mode callback %q", method)
		}
		mu.Lock()
		if closing {
			mu.Unlock()
			return nil, context.Canceled
		}
		callbacks.Add(1)
		mu.Unlock()
		defer callbacks.Done()
		return callback(ctx, method, payload)
	})
	if err != nil {
		return err
	}
	defer func() {
		cancel()
		mu.Lock()
		closing = true
		mu.Unlock()
		_ = worker.peer.Close()
		<-worker.done
		callbacks.Wait()
	}()
	reply, err := worker.peer.call(ctx, method, request)
	if err != nil {
		return err
	}
	return json.Unmarshal(reply, result)
}
