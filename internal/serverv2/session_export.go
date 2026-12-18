package serverv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

type sessionExport struct {
	Info     sessionReadInfo   `json:"info"`
	Messages []json.RawMessage `json:"messages"`
}

func sessionExportHandler(sessions *session.Store, history *transcript.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := sessionPathID(w, r)
		if !ok {
			return
		}
		sanitize, reason := queryString(r.URL.RawQuery, "sanitize")
		if reason != "" || (sanitize != nil && *sanitize != "true" && *sanitize != "false") {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "sanitize", `Expected "true" | "false"`))
			return
		}

		ctx := r.Context()
		row, err := sessions.GetV2(ctx, id)
		switch {
		case errors.Is(err, session.ErrNotFound):
			writeSessionNotFound(w, id)
			return
		case err != nil:
			writeUnexpected(w, r, err)
			return
		}
		entries, err := history.List(ctx, id, transcript.Filter{Order: "asc"})
		switch {
		case errors.Is(err, transcript.ErrSessionNotFound):
			writeSessionNotFound(w, id)
			return
		case err != nil:
			writeUnexpected(w, r, err)
			return
		}
		redact := sanitize != nil && *sanitize == "true"
		data := sessionExport{Info: nativeSession(row), Messages: make([]json.RawMessage, 0, len(entries))}
		for _, entry := range entries {
			raw, err := projectHistoryEntry(entry, livePromptText{})
			if err != nil {
				writeUnexpected(w, r, err)
				return
			}
			settled, err := settledExportMessage(entry.Type, raw)
			if err != nil {
				writeUnexpected(w, r, err)
				return
			}
			if !settled {
				continue
			}
			if redact {
				raw, err = sanitizeExportMessage(raw, entry.ID, entry.Type)
				if err != nil {
					writeUnexpected(w, r, err)
					return
				}
			}
			data.Messages = append(data.Messages, raw)
		}
		if redact {
			sanitizeExportInfo(&data.Info)
		}
		writeJSON(w, http.StatusOK, dataResponse[sessionExport]{Data: data})
	}
}

func settledExportMessage(kind string, raw json.RawMessage) (bool, error) {
	switch kind {
	case "assistant":
		var message struct {
			Time struct {
				Completed *float64 `json:"completed"`
			} `json:"time"`
		}
		err := json.Unmarshal(raw, &message)
		return message.Time.Completed != nil, err
	case "shell", "compaction":
		var message struct {
			Status string `json:"status"`
		}
		err := json.Unmarshal(raw, &message)
		return message.Status != "running", err
	default:
		return true, nil
	}
}

func sanitizeExportInfo(info *sessionReadInfo) {
	if info.Title != nil {
		title := exportRedaction(*info.Title, "session-title", info.ID)
		info.Title = &title
	}
	info.Location.Directory = "/" + exportRedaction(info.Location.Directory, "session-directory", info.ID)
	if len(info.Revert) != 0 {
		var staged sessionRevert
		if err := json.Unmarshal(info.Revert, &staged); err == nil {
			for i := range staged.Files {
				file := &staged.Files[i]
				file.File = exportRedaction(file.File, "revert-file", strconv.Itoa(i))
				file.Patch = exportRedaction(file.Patch, "revert-patch", strconv.Itoa(i))
			}
			info.Revert, _ = json.Marshal(staged)
		} else {
			info.Revert = nil
		}
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal(info.Metadata, &metadata) == nil && len(metadata) > 0 {
		info.Metadata, _ = json.Marshal(exportRedactionMarker("session-metadata", info.ID))
	}
}

func sanitizeExportMessage(raw json.RawMessage, id, kind string) (json.RawMessage, error) {
	var record map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&record); err != nil {
		return nil, err
	}
	redactExportMetadata(record, "metadata", "message-metadata", id)
	switch kind {
	case "user":
		redactExportField(record, "text", "text", id)
		for i, file := range exportObjects(record, "files") {
			file["data"] = ""
			file["source"] = map[string]string{"type": "inline"}
			redactExportField(file, "name", "file-name", strconv.Itoa(i))
			redactExportField(file, "description", "file-description", strconv.Itoa(i))
			mention, _ := file["mention"].(map[string]any)
			redactExportField(mention, "text", "file-mention", strconv.Itoa(i))
		}
		for i, agent := range exportObjects(record, "agents") {
			redactExportField(agent, "name", "agent-name", strconv.Itoa(i))
			mention, _ := agent["mention"].(map[string]any)
			redactExportField(mention, "text", "agent-mention", strconv.Itoa(i))
		}
		for i, skill := range exportObjects(record, "skills") {
			redactExportField(skill, "name", "skill-name", strconv.Itoa(i))
			redactExportField(skill, "text", "skill", strconv.Itoa(i))
			mention, _ := skill["mention"].(map[string]any)
			redactExportField(mention, "text", "skill-mention", strconv.Itoa(i))
		}
	case "synthetic":
		redactExportField(record, "text", "synthetic", id)
		redactExportField(record, "description", "synthetic-description", id)
	case "system", "skill":
		redactExportField(record, "text", kind, id)
	case "shell":
		redactExportField(record, "command", "shell-command", id)
		output, _ := record["output"].(map[string]any)
		redactExportField(output, "output", "shell-output", id)
	case "assistant":
		for _, part := range exportObjects(record, "content") {
			partType, _ := part["type"].(string)
			if part["native"] != nil {
				part["native"] = exportRedactionMarker(partType+"-native", id)
			}
			switch partType {
			case "text", "reasoning":
				redactExportField(part, "text", partType, id)
			case "tool":
				state, _ := part["state"].(map[string]any)
				sanitizeExportToolState(state, id)
			}
		}
	case "compaction":
		if record["status"] != "failed" {
			redactExportField(record, "summary", "compaction-summary", id)
		}
		if record["status"] == "completed" {
			redactExportMetadata(record, "native", "compaction-native", id)
		}
	}
	return json.Marshal(record)
}

func sanitizeExportToolState(state map[string]any, id string) {
	if state == nil {
		return
	}
	if state["status"] == "streaming" {
		redactExportField(state, "input", "tool-input", id)
		return
	}
	state["input"] = exportRedactionMarker("tool-input", id)
	if _, exists := state["metadata"]; exists || state["status"] == "running" {
		state["metadata"] = exportRedactionMarker("tool-metadata", id)
	}
	for _, item := range exportObjects(state, "content") {
		if item["type"] == "text" {
			redactExportField(item, "text", "tool-output", id)
		} else {
			redactExportField(item, "uri", "tool-file-uri", id)
			redactExportField(item, "name", "tool-file-name", id)
		}
	}
}

func exportObjects(record map[string]any, field string) iter.Seq2[int, map[string]any] {
	return func(yield func(int, map[string]any) bool) {
		values, _ := record[field].([]any)
		for i, value := range values {
			if object, ok := value.(map[string]any); ok && !yield(i, object) {
				return
			}
		}
	}
}

func redactExportField(record map[string]any, field, kind, id string) {
	if value, ok := record[field].(string); ok {
		record[field] = exportRedaction(value, kind, id)
	}
}

func redactExportMetadata(record map[string]any, field, kind, id string) {
	if metadata, ok := record[field].(map[string]any); ok && len(metadata) > 0 {
		record[field] = exportRedactionMarker(kind, id)
	}
}

func exportRedactionMarker(kind, id string) map[string]string {
	return map[string]string{"redacted": kind + ":" + id}
}

func exportRedaction(value, kind, id string) string {
	if strings.TrimFunc(value, func(r rune) bool { return r == '\ufeff' || (unicode.IsSpace(r) && r != '\u0085') }) == "" {
		return value
	}
	return "[redacted:" + kind + ":" + id + "]"
}
