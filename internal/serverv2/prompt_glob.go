package serverv2

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

const globToolName = "glob"

type globInput struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
	Hidden  bool   `json:"hidden"`
	Limit   int    `json:"limit"`
}

func globToolDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        globToolName,
		Description: `Search file paths using a glob pattern (examples: "**/*.ts", "src/**/*.tsx").`,
		InputSchema: map[string]any{
			"type": "object", "required": []string{"pattern"}, "additionalProperties": false,
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Glob pattern to match files against"},
				"path":    map[string]any{"type": "string", "description": "Directory to search. Defaults to the current working directory."},
				"hidden":  map[string]any{"type": "boolean", "description": "Include hidden files and directories (default: false)."},
				"limit":   map[string]any{"type": "integer", "description": "Maximum number of matching files to return (default: 100)."},
			},
		},
	}
}

func (tools *promptTools) globFiles(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	raw := span.State.Input
	input := globInput{Path: ".", Limit: searchDefaultLimit}
	metadata, err := decodeSearchInput(globToolName, raw, &input)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := metadata["pattern"]; !ok {
		return nil, nil, invalidToolArgument(globToolName, "pattern", "Missing key", raw)
	}
	if input.Limit < 1 {
		return nil, nil, invalidToolArgument(globToolName, "limit", "Expected a value greater than 0", raw)
	}
	delete(metadata, "pattern")
	if input.Path == "undefined" || input.Path == "null" {
		input.Path = "."
		delete(metadata, "path")
	}
	metadata["root"] = input.Path
	maxBytes, machines := searchSettings(turn)
	failed := shellToolFault("Unable to find files matching %s", input.Pattern)
	save := []string{"*"}
	target, err := tools.authorizeSearch(ctx, turn, input.Path, machines, permissionInput{
		Action: globToolName, Resources: []string{input.Pattern}, Save: &save, Metadata: metadata,
		Source: &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}, Agent: &agent,
	}, failed)
	if err != nil {
		return nil, nil, err
	}
	if !target.info.IsDir() {
		return nil, nil, shellToolFault("Search path is not a directory: %s", input.Path)
	}
	if !target.unchanged() {
		return nil, nil, shellToolFault("The search path changed before glob")
	}
	paths, truncated, err := runRipgrepGlob(ctx, tools.ripgrep, target, input, maxBytes, failed)
	if err != nil {
		return nil, nil, err
	}
	if !target.unchanged() {
		return nil, nil, shellToolFault("The search path changed during glob")
	}
	count := len(paths)
	if count == 0 {
		paths = []string{"No files found"}
	}
	if truncated {
		paths = append(paths, "", fmt.Sprintf("(Results are truncated: showing first %d results. Consider using a more specific path or pattern.)", count))
	}
	content, err := shellTextContent([]string{strings.Join(paths, "\n")})
	return content, map[string]any{"count": count, "truncated": truncated}, err
}

func runRipgrepGlob(ctx context.Context, binary string, target promptSearchTarget, input globInput, maxBytes int, failed error) ([]string, bool, error) {
	search, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	args := []string{"--no-config", "--files", "--null", "--glob=" + input.Pattern, "--glob=!**/.git/**"}
	if input.Hidden {
		args = append(args, "--hidden")
	} else {
		// A positive --glob can match a hidden path even without --hidden.
		args = append(args, "--glob=!**/.*")
	}
	cmd := exec.CommandContext(search, binary, args...)
	cmd.Dir = target.resolved
	stderr := &grepDiagnostic{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, failed
	}
	if err := cmd.Start(); err != nil {
		return nil, false, failed
	}
	var paths []string
	var readErr error
	truncated := false
	reader := bufio.NewReaderSize(stdout, 64<<10)
	for {
		var name []byte
		name, readErr = reader.ReadSlice(0)
		if readErr != nil {
			break
		}
		path := filepath.Join(target.requested, string(name[:len(name)-1]))
		maxBytes -= len(path) + 1
		if len(paths) == input.Limit || maxBytes < 0 {
			truncated = true
			break
		}
		paths = append(paths, path)
	}
	if truncated || readErr != io.EOF {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if search.Err() != nil {
		return nil, false, searchTimeoutFault()
	}
	if truncated {
		return paths, true, nil
	}
	if waitErr == nil && readErr == io.EOF {
		return paths, false, nil
	}
	var exit *exec.ExitError
	if errors.As(waitErr, &exit) && readErr == io.EOF {
		if exit.ExitCode() == 1 {
			return paths, false, nil
		}
		message := strings.TrimSpace(stderr.buffer.String())
		if glob, ok := strings.CutPrefix(strings.TrimPrefix(message, "rg: "), "error parsing glob "); ok {
			return nil, false, shellToolFault("Invalid glob in pattern %s", glob)
		}
	}
	return nil, false, failed
}
