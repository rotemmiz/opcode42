package serverv2

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func toolOutputLimits(turn promptExecution) (maxLines, maxBytes int) {
	maxLines, maxBytes = 2000, readPageBytes
	if scope := turn.referenceScope; scope != nil {
		if entries := scope.entries.Load(); entries != nil {
			for _, entry := range slices.Backward(*entries) {
				if output, ok := entry.Info["tool_output"].(map[string]any); ok {
					maxLines = toolOutputLimit(output["max_lines"], maxLines)
					maxBytes = toolOutputLimit(output["max_bytes"], maxBytes)
					break
				}
			}
		}
	}
	return maxLines, maxBytes
}

func toolOutputLimit(value any, fallback int) int {
	if size, ok := value.(float64); ok && size >= 0 && size < float64(int(^uint(0)>>1)) {
		return int(size)
	}
	return fallback
}

// Keep an in-budget preview and make the complete result available to read.
func (tools *promptTools) limitToolOutput(turn promptExecution, text string, metadata map[string]any) []string {
	maxLines, maxBytes := toolOutputLimits(turn)
	total := toolOutputLineCount(text)
	if total <= maxLines && len(text) <= maxBytes {
		metadata["truncated"] = false
		return []string{text}
	}
	end := min(len(text), maxBytes)
	for end < len(text) && end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	if end > 0 && end < len(text) && text[end-1] == '\r' && text[end] == '\n' {
		end--
	}
	offset := 0
	for range min(maxLines, total) {
		next := strings.IndexByte(text[offset:end], '\n')
		if next == -1 {
			offset = end
			break
		}
		offset += next + 1
	}
	prefix := text[:offset]
	preview := strings.TrimSuffix(prefix, "\n")
	if len(preview) != len(prefix) {
		preview = strings.TrimSuffix(preview, "\r")
	}
	shown := toolOutputLineCount(prefix)
	rangeText := fmt.Sprint(shown, " lines")
	if shown != 0 {
		rangeText = fmt.Sprintf("lines 1-%d", shown)
	}
	totalText := fmt.Sprint(total)
	if offset != 0 && offset < len(text) && !strings.HasPrefix(text[len(preview):], "\n") &&
		!strings.HasPrefix(text[len(preview):], "\r\n") {
		totalText += " (last line cut)"
	}
	return tools.savedToolOutput(text, preview, rangeText, totalText, metadata)
}

func toolOutputLineCount(text string) int {
	if text == "" {
		return 0
	}
	return 1 + strings.Count(strings.TrimSuffix(text, "\n"), "\n")
}

func (tools *promptTools) savedToolOutput(text, preview, shown, total string, metadata map[string]any) []string {
	metadata["truncated"] = true
	status := "full output could not be saved"
	if path, err := tools.saveToolOutput(text); err == nil {
		metadata["outputPath"] = path
		status = "full output saved to " + path
	}
	marker := fmt.Sprintf("[showing %s of %s; %s]", shown, total, status)
	if preview == "" {
		return []string{marker}
	}
	return []string{preview, marker}
}

func (tools *promptTools) saveToolOutput(text string) (string, error) {
	if err := os.MkdirAll(tools.outputDir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(tools.outputDir, "tool_")
	if err != nil {
		return "", err
	}
	_, writeErr := file.WriteString(text)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	tools.pruneToolOutput(time.Now())
	return file.Name(), nil
}

func (tools *promptTools) pruneToolOutput(now time.Time) {
	previous := tools.outputSweep.Load()
	if now.Unix()-previous < int64(time.Hour/time.Second) || !tools.outputSweep.CompareAndSwap(previous, now.Unix()) {
		return
	}
	entries, _ := os.ReadDir(tools.outputDir)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "tool_") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > 7*24*time.Hour {
			_ = os.Remove(filepath.Join(tools.outputDir, entry.Name()))
		}
	}
}
