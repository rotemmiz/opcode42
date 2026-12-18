package serverv2

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

const (
	grepToolName     = "grep"
	grepPreviewChars = 2000
)

type grepInput struct {
	Pattern       string `json:"pattern"`
	Path          string `json:"path"`
	Include       string `json:"include"`
	Literal       bool   `json:"literal"`
	CaseSensitive bool   `json:"caseSensitive"`
	Limit         int    `json:"limit"`
}

func findRipgrep() string {
	if executable, err := os.Executable(); err == nil {
		if path, err := exec.LookPath(filepath.Join(filepath.Dir(executable), "rg")); err == nil {
			return path
		}
	}
	path, _ := exec.LookPath("rg")
	return path
}

func grepToolDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: grepToolName,
		Description: "Search file contents using ripgrep's regular expression syntax or literal text matching. " +
			"Use it to locate specific code, symbols, or text patterns, and narrow searches with `path` or `include`. " +
			"Returns matching file paths, line numbers, and line previews.",
		InputSchema: map[string]any{
			"type": "object", "required": []string{"pattern"}, "additionalProperties": false,
			"properties": map[string]any{
				"pattern":       map[string]any{"type": "string", "minLength": 1, "description": "Regular expression or literal text to match in file contents."},
				"path":          map[string]any{"type": "string", "description": "File or directory to search. Defaults to the current working directory."},
				"include":       map[string]any{"type": "string", "description": "Glob pattern to filter files (for example, \"*.js\" or \"*.{ts,tsx}\")"},
				"literal":       map[string]any{"type": "boolean", "description": "Treat `pattern` as exact text instead of a regular expression (default: false)."},
				"caseSensitive": map[string]any{"type": "boolean", "description": "Use case-sensitive matching (default: true)."},
				"limit":         map[string]any{"type": "integer", "description": "Maximum number of matching lines to return (default: 100)"},
			},
		},
	}
}

func (tools *promptTools) grepFiles(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	raw := span.State.Input
	input := grepInput{Path: ".", CaseSensitive: true, Limit: searchDefaultLimit}
	metadata, err := decodeSearchInput(grepToolName, raw, &input)
	if err != nil {
		return nil, nil, err
	}
	if input.Pattern == "" {
		return nil, nil, invalidToolArgument(grepToolName, "pattern", "Pattern must not be empty", raw)
	}
	if input.Limit < 1 {
		return nil, nil, shellToolFault("Invalid grep argument: limit must be positive")
	}
	delete(metadata, "pattern")
	metadata["root"] = "."

	maxBytes, machines := searchSettings(turn)
	failed := shellToolFault("Unable to grep for %s", input.Pattern)
	save := []string{"*"}
	target, err := tools.authorizeSearch(ctx, turn, input.Path, machines, permissionInput{
		Action: grepToolName, Resources: []string{input.Pattern}, Save: &save, Metadata: metadata,
		Source: &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}, Agent: &agent,
	}, failed)
	if err != nil {
		return nil, nil, err
	}
	if !target.info.IsDir() && !target.info.Mode().IsRegular() {
		return nil, nil, failed
	}
	if !target.unchanged() {
		return nil, nil, shellToolFault("The search path changed before grep")
	}
	cwd := target.resolved
	var file *os.File
	if !target.info.IsDir() {
		root, name, err := openWriteParent(target.resolved)
		if err != nil {
			return nil, nil, failed
		}
		defer func() { _ = root.Close() }()
		file, err = openWorkspaceFile(root, name)
		if err != nil {
			return nil, nil, failed
		}
		defer func() { _ = file.Close() }()
		if info, err := file.Stat(); err != nil || !os.SameFile(target.info, info) {
			return nil, nil, shellToolFault("The search path changed before grep")
		}
		cwd = filepath.Dir(target.resolved)
	}
	result, err := runRipgrep(ctx, tools.ripgrep, cwd, target.requested, file, input, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	if !target.unchanged() {
		return nil, nil, shellToolFault("The search path changed during grep")
	}
	text, truncated := result.render(maxBytes)
	content, err := shellTextContent([]string{text})
	return content, map[string]any{"matches": result.count, "truncated": truncated}, err
}

type grepText struct {
	Text  string `json:"text"`
	Bytes []byte `json:"bytes"`
}

func (text grepText) value() string {
	if text.Bytes != nil {
		return strings.ToValidUTF8(string(text.Bytes), "\ufffd")
	}
	return text.Text
}

type grepRecord struct {
	Type string `json:"type"`
	Data struct {
		Path       grepText `json:"path"`
		Lines      grepText `json:"lines"`
		LineNumber int      `json:"line_number"`
		Submatches []struct {
			Start int `json:"start"`
		} `json:"submatches"`
	} `json:"data"`
}

type grepResult struct {
	// Retain only the prefix that can fit in the tool result. Continue
	// counting until the requested limit so metadata is independent of size.
	rows  []string
	count int
	more  bool
}

func runRipgrep(ctx context.Context, binary, cwd, displayPath string, file *os.File, input grepInput, maxBytes int) (grepResult, error) {
	search, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	args := []string{"--no-config", "--json", "--hidden", "--no-messages"}
	if input.Literal {
		args = append(args, "--fixed-strings")
	}
	if !input.CaseSensitive {
		args = append(args, "--ignore-case")
	}
	if input.Include != "" {
		args = append(args, "--glob="+input.Include)
	}
	pathArg := "."
	if file != nil {
		pathArg = "-"
	}
	cmd := exec.CommandContext(search, binary, append(args, "--glob=!**/.git/**", "--", input.Pattern, pathArg)...)
	cmd.Dir = cwd
	if file != nil {
		cmd.Stdin = file
	}
	stderr := &grepDiagnostic{}
	cmd.Stderr = stderr
	failed := shellToolFault("Unable to grep for %s", input.Pattern)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return grepResult{}, failed
	}
	if err := cmd.Start(); err != nil {
		return grepResult{}, failed
	}
	var result grepResult
	var previousPath string
	remaining := maxBytes
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	for scanner.Scan() {
		var row grepRecord
		if err = json.Unmarshal(scanner.Bytes(), &row); err != nil {
			break
		}
		if row.Type != "match" {
			continue
		}
		if result.count == input.Limit {
			result.more = true
			break
		}
		result.count++
		if remaining <= 0 {
			continue
		}
		path := displayPath
		if file == nil {
			path = filepath.Join(displayPath, row.Data.Path.value())
		}
		preview, note := row.preview()
		line := fmt.Sprintf("\n  Line %d%s: %s", row.Data.LineNumber, note, preview)
		if previousPath != path {
			line = "\n" + path + ":" + line
			if previousPath != "" {
				line = "\n" + line
			}
		}
		previousPath = path
		remaining -= len(line)
		if remaining >= 0 {
			result.rows = append(result.rows, line)
		}
	}
	if err != nil || scanner.Err() != nil || result.more {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return grepResult{}, ctx.Err()
	}
	if search.Err() != nil {
		return grepResult{}, searchTimeoutFault()
	}
	if err != nil || scanner.Err() != nil {
		return grepResult{}, failed
	}
	if waitErr == nil || result.more {
		return result, nil
	}
	var exit *exec.ExitError
	if errors.As(waitErr, &exit) {
		switch exit.ExitCode() {
		case 1:
			return grepResult{}, nil
		case 2:
			message := strings.TrimSpace(stderr.buffer.String())
			if glob, ok := strings.CutPrefix(strings.TrimPrefix(message, "rg: "), "error parsing glob "); ok {
				return grepResult{}, shellToolFault("Invalid glob in include %s", glob)
			}
			if strings.Contains(message, "regex parse error") || strings.Contains(message, "error parsing regex") {
				return grepResult{}, shellToolFault("Invalid regex pattern: %s", message)
			}
			return result, nil
		}
	}
	return grepResult{}, failed
}

type grepDiagnostic struct{ buffer bytes.Buffer }

func (output *grepDiagnostic) Write(data []byte) (int, error) {
	const maxDiagnostic = 8 << 10
	_, _ = output.buffer.Write(data[:min(len(data), maxDiagnostic-output.buffer.Len())])
	return len(data), nil
}

func (row grepRecord) preview() (string, string) {
	line := row.Data.Lines.value()
	if len(line) <= grepPreviewChars {
		return line, ""
	}
	units := utf16.Encode([]rune(line))
	if len(units) <= grepPreviewChars {
		return line, ""
	}
	at := 0
	if len(row.Data.Submatches) > 0 {
		raw := line
		if row.Data.Lines.Bytes != nil {
			raw = string(row.Data.Lines.Bytes)
		}
		prefix := raw[:min(row.Data.Submatches[0].Start, len(raw))]
		at = len(utf16.Encode([]rune(strings.ToValidUTF8(prefix, "\ufffd"))))
	}
	start := max(0, min(at-grepPreviewChars/2, len(units)-grepPreviewChars))
	clipStart := start
	if units[clipStart] >= 0xdc00 && units[clipStart] <= 0xdfff {
		clipStart++
	}
	end := min(clipStart+grepPreviewChars, len(units))
	clipEnd := end
	if end < len(units) && units[end-1] >= 0xd800 && units[end-1] <= 0xdbff {
		clipEnd--
	}
	preview := string(utf16.Decode(units[clipStart:clipEnd]))
	if start > 0 {
		preview = "..." + preview
	}
	if end < len(units) {
		preview += "..."
	}
	count := len(row.Data.Submatches)
	switch {
	case count >= 100:
		return preview, " (100+ matches, showing the first)"
	case count > 1:
		return preview, fmt.Sprintf(" (%d matches, showing the first)", count)
	default:
		return preview, ""
	}
}

func (result grepResult) render(maxBytes int) (string, bool) {
	if result.count == 0 {
		return "No matches found", false
	}
	notice := func(shown int) string {
		return fmt.Sprintf("\n\n(Results are truncated: showing first %d results. Consider using a more specific path or pattern.)", shown)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Found %d matches", result.count)
	budget := maxBytes - len(notice(result.count))
	shown := 0
	for _, row := range result.rows {
		if text.Len()+len(row) > budget {
			break
		}
		text.WriteString(row)
		shown++
	}
	truncated := result.more || shown < result.count
	if truncated {
		text.WriteString(notice(shown))
	}
	return text.String(), truncated
}
