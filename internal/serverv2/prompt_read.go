package serverv2

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

const (
	readPageLines = 2000
	readPageBytes = 50 * 1024
	readLineChars = 2000
)

func readToolDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: "read", Description: "Read a UTF-8 text file, image, or PDF, or list a directory, including MCP skill paths. Use offset and limit to read a section.",
		InputSchema: map[string]any{
			"type": "object", "required": []string{"path"}, "additionalProperties": false,
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "File or directory to read, absolute or relative to the workspace"},
				"offset": map[string]any{"type": "integer", "minimum": 1, "description": "First line or directory entry to read (1-based)"},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": readPageLines},
			},
		},
	}
}

func (tools *promptTools) readFile(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	input := struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}{Offset: 1, Limit: readPageLines}
	if err := json.Unmarshal(span.State.Input, &input); err != nil || input.Path == "" || input.Offset < 1 || input.Limit < 1 || input.Limit > readPageLines {
		return nil, nil, shellToolFault("Invalid read arguments")
	}
	permission := permissionInput{Agent: &agent, Source: &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}}
	if strings.HasPrefix(input.Path, "skill://") {
		return tools.readModelSkillPath(ctx, turn, input.Path, input.Offset, input.Limit, permission)
	}
	file, err := tools.readToolFile(ctx, turn, input.Path, 0, nil, toolReadContent, permission)
	if errors.Is(err, os.ErrNotExist) {
		directory, _ := turn.fileWorkspace()
		return nil, nil, missingReadFile(input.Path, resolveLocationPath(directory, input.Path))
	}
	if err != nil {
		return nil, nil, err
	}
	var text string
	var truncated bool
	if file.Kind == "directory" {
		entries := make([]string, 0, len(file.entries))
		for _, entry := range file.entries {
			switch {
			case entry.IsDir():
				entries = append(entries, entry.Name()+"/")
			case entry.Type().IsRegular():
				entries = append(entries, entry.Name())
			}
		}
		text, truncated = readDirectoryPage(input.Path, entries, input.Offset, input.Limit)
	} else {
		if mediaType := readableMediaType(file.Data); mediaType != "" {
			return readMediaContent(input.Path, mediaType, file.Data)
		}
		if !utf8.Valid(file.Data) || bytes.IndexByte(file.Data, 0) >= 0 {
			return nil, nil, shellToolFault("Cannot read binary file: %s", input.Path)
		}
		text, truncated = readTextPage(input.Path, string(file.Data), input.Offset, input.Limit)
	}
	content, err := shellTextContent([]string{text})
	return content, map[string]any{"truncated": truncated}, err
}

func readableMediaType(data []byte) string {
	switch mime := http.DetectContentType(data); mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf":
		return mime
	default:
		return ""
	}
}

func readMediaContent(path, mime string, data []byte) ([]json.RawMessage, map[string]any, error) {
	if len(data) > maxPromptFileBytes {
		return nil, nil, readMediaTooLarge(path)
	}
	metadata := map[string]any{"truncated": false}
	message := "Image read successfully"
	if mime == "application/pdf" {
		message = "PDF read successfully"
	}
	if !readImageDecodes(mime, data) {
		content, err := shellTextContent([]string{message, "[1 image omitted: could not be decoded.]"})
		return content, metadata, err
	}
	content, err := shellTextContent([]string{message})
	if err != nil {
		return nil, nil, err
	}
	file := toolFileContent(base64.StdEncoding.EncodeToString(data), mime)
	file["name"] = path
	encoded, err := json.Marshal(file)
	return append(content, encoded), metadata, err
}

func readImageDecodes(mime string, data []byte) bool {
	switch mime {
	case "image/png", "image/jpeg", "image/gif":
		bounds, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return false
		}
		// Validate the body when the decoded bitmap fits the attachment budget.
		// The largest standard-library pixel format uses eight bytes per pixel.
		if bounds.Height > 0 && bounds.Width <= maxPromptFileBytes/8/bounds.Height {
			_, _, err = image.Decode(bytes.NewReader(data))
		}
		return err == nil
	default:
		return true
	}
}

func readMediaTooLarge(path string) error {
	return promptFault{Type: "unknown", Message: fmt.Sprintf("Media exceeds %d byte ingestion limit: %s", maxPromptFileBytes, path)}
}

func missingReadFile(path, absolute string) error {
	folder := filepath.Dir(absolute)
	for {
		parent := filepath.Dir(folder)
		if parent == folder {
			break
		}
		if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
			break
		}
		if dir, err := os.Stat(parent); err == nil && dir.IsDir() {
			return shellToolFault("File not found: %s\n\nThe folder %s does not exist. The nearest folder that does is %s.", path, folder, parent)
		}
		folder = parent
	}
	return shellToolFault("File not found: %s", path)
}

func readDirectoryPage(path string, entries []string, offset, limit int) (string, bool) {
	start := offset - 1
	if start >= len(entries) {
		return "Read directory " + path + ", 0 entries", false
	}
	order := collate.New(language.English)
	slices.SortFunc(entries, func(a, b string) int {
		aDirectory, bDirectory := strings.HasSuffix(a, "/"), strings.HasSuffix(b, "/")
		if aDirectory != bDirectory {
			if aDirectory {
				return -1
			}
			return 1
		}
		return order.CompareString(a, b)
	})
	end := start + min(len(entries)-start, limit)
	text := fmt.Sprintf("Read directory %s, entries %d-%d\n%s", path, offset, end, strings.Join(entries[start:end], "\n"))
	if end < len(entries) {
		return fmt.Sprintf("%s\n[Output truncated. Continue reading with offset: %d]", text, end+1), true
	}
	return text, false
}

func readTextPage(path, text string, offset, limit int) (string, bool) {
	text = strings.TrimPrefix(text, "\ufeff")
	if text == "" {
		return "Read file " + path + ", 0 lines", false
	}
	var page strings.Builder
	number, count, next := 0, 0, 0
	last := ""
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		number++
		line = strings.TrimSuffix(line, "\r")
		if at := readLineExcerpt(line); at < len(line) {
			line = line[:at] + "... (line truncated to 2000 chars)"
		}
		if number < offset {
			last = line
			continue
		}
		if count == limit || page.Len()+len(line)+32 > readPageBytes {
			next = number
			break
		}
		fmt.Fprintf(&page, "\n%d: %s", number, line)
		count++
	}
	if count == 0 {
		unit := "lines"
		if number == 1 {
			unit = "line"
		}
		return fmt.Sprintf("Read file %s, lines %d-%d (offset %d is past the end; the file has %d %s)\n%d: %s",
			path, number, number, offset, number, unit, number, last), false
	}
	if next != 0 {
		fmt.Fprintf(&page, "\n[Output truncated. Continue reading with offset: %d]", next)
	}
	return fmt.Sprintf("Read file %s, lines %d-%d%s", path, offset, offset+count-1, page.String()), next != 0
}

func readLineExcerpt(line string) int {
	if len(line) <= readLineChars {
		return len(line)
	}
	remaining := readLineChars
	for at := range line {
		if remaining == 0 {
			return at
		}
		remaining--
	}
	return len(line)
}
