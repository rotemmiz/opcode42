package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

func editToolDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: "edit", Description: "Replace exact text in a file. Copy indentation without line numbers. " +
			"The tool falls back to typographic variants and then to trailing whitespace on whole lines. " +
			"oldString must match once unless replaceAll is true. Use write to create a file.",
		InputSchema: map[string]any{
			"type": "object", "required": []string{"path", "oldString", "newString"}, "additionalProperties": false,
			"properties": map[string]any{
				"path":       map[string]string{"type": "string"},
				"oldString":  map[string]string{"type": "string"},
				"newString":  map[string]string{"type": "string"},
				"replaceAll": map[string]string{"type": "boolean"},
			},
		},
	}
}

func (tools *promptTools) editFile(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	var input struct {
		Path       string  `json:"path"`
		OldString  *string `json:"oldString"`
		NewString  *string `json:"newString"`
		ReplaceAll bool    `json:"replaceAll"`
	}
	if err := json.Unmarshal(span.State.Input, &input); err != nil || input.Path == "" || input.OldString == nil || input.NewString == nil {
		return nil, nil, shellToolFault("An edit path, oldString, and newString are required")
	}
	if *input.OldString == *input.NewString {
		return nil, nil, shellToolFault("No changes to apply: oldString and newString are identical.")
	}
	if *input.OldString == "" {
		return nil, nil, shellToolFault("oldString must not be empty. Use write to create or overwrite a file.")
	}
	permission := permissionInput{Agent: &agent, Source: &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}}
	file, err := openToolFile(turn, input.Path, func(scopes []string) error {
		external := permission
		external.Action, external.Resources, external.Save = "external_directory", scopes, &scopes
		return tools.authorizePromptTool(ctx, turn.row.ID, external)
	})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = file.root.Close() }()
	before, err := readFilePreimage(file.root, file.name, false)
	if before.info != nil && before.info.IsDir() {
		return nil, nil, shellToolFault("Path is a directory, not a file: %s", input.Path)
	}
	if err != nil {
		return nil, nil, err
	}
	if before.info == nil {
		return nil, nil, shellToolFault("File not found: %s", input.Path)
	}
	if !utf8.Valid(before.preview) {
		return nil, nil, shellToolFault("Unable to edit %s: file is not valid UTF-8. It was left unchanged because rewriting it as text would replace every byte that is not UTF-8 with U+FFFD; change it with a tool that preserves its bytes, or convert it to UTF-8 first", input.Path)
	}
	const bom = "\ufeff"
	preview := before
	preview.preview = bytes.TrimPrefix(before.preview, []byte(bom))
	var content string
	var count int
	var editErr error
	if before.capped {
		editErr = shellToolFault("Unable to edit %s: the file exceeds the edit size limit", input.Path)
	} else {
		content, count, editErr = replaceEditText(input.Path, string(preview.preview), *input.OldString, *input.NewString, input.ReplaceAll)
	}
	var change *vcsFileDiff
	if editErr == nil {
		diff, err := previewWrite(ctx, file.resources[0], preview, content)
		if err != nil {
			return nil, nil, err
		}
		change = &diff
	}
	// A configured deny takes precedence over match failures so the result
	// cannot reveal whether a protected file contains the requested text.
	if err := tools.authorizePromptTool(ctx, turn.row.ID, file.editPermission(permission, change)); err != nil {
		return nil, nil, err
	}
	if editErr != nil {
		return nil, nil, editErr
	}
	if len(preview.preview) != len(before.preview) && !strings.HasPrefix(content, bom) {
		content = bom + content
	}
	if err := file.install(ctx, turn, content, before, toolWriteOptions{}); err != nil {
		return nil, nil, err
	}
	replacement := "replacement"
	if count != 1 {
		replacement += "s"
	}
	output, err := shellTextContent([]string{fmt.Sprintf("Edited %s (%d %s)", change.File, count, replacement)})
	return output, map[string]any{"files": []vcsFileDiff{*change}}, err
}

func replaceEditText(path, source, old, replacement string, replaceAll bool) (string, int, error) {
	const crlf = "\r\n"
	endingsOnly := strings.ReplaceAll(old, "\r", "") == strings.ReplaceAll(replacement, "\r", "")
	if !endingsOnly {
		old = strings.ReplaceAll(old, crlf, "\n")
		replacement = strings.ReplaceAll(replacement, crlf, "\n")
		crlfCount := strings.Count(source, crlf)
		if crlfCount > 0 {
			if crlfCount == strings.Count(source, "\n") {
				old = strings.ReplaceAll(old, "\n", crlf)
				replacement = strings.ReplaceAll(replacement, "\n", crlf)
			} else if strings.Contains(old, "\n") || strings.Contains(replacement, "\n") {
				return "", 0, shellToolFault("Unable to edit %s: multiline edits in files with mixed line endings are not supported", path)
			}
		}
	}
	count := strings.Count(source, old)
	if count == 0 && !endingsOnly {
		content, matches, err := replaceFoldedEdit(path, source, old, replacement, replaceAll, false)
		if matches == 0 && err == nil {
			content, matches, err = replaceFoldedEdit(path, source, old, replacement, replaceAll, true)
		}
		if matches != 0 || err != nil {
			return content, matches, err
		}
	}
	if count == 0 {
		return "", 0, shellToolFault("Could not find oldString in %s. It must match exactly, including whitespace and indentation.", path)
	}
	if count > 1 && !replaceAll {
		return "", 0, ambiguousEdit(count)
	}
	if growth := len(replacement) - len(old); growth > 0 && count > (vcsPatchBudget-len(source))/growth {
		return "", 0, shellToolFault("Unable to edit %s: the result exceeds the edit size limit", path)
	}
	content := strings.ReplaceAll(source, old, replacement)
	return checkEditResult(path, source, content, count)
}

func ambiguousEdit(count int) error {
	return shellToolFault("Found %d matches for oldString, but expected exactly one. Add more surrounding context to make oldString unique, or set replaceAll to true to replace every occurrence.", count)
}

func checkEditResult(path, source, content string, count int) (string, int, error) {
	if content == source {
		return "", 0, shellToolFault("No changes to apply: the edit leaves %s unchanged. Line endings follow the file; to change them, write \\r explicitly in oldString or newString.", path)
	}
	return content, count, nil
}
