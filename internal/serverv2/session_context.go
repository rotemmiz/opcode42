package serverv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/rotemmiz/opcode42/internal/transcript"
)

const contextDecodeError = "Unexpected server error. Check server logs for details."

func sessionContextHandler(store *transcript.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID, ok := sessionPathID(w, r)
		if !ok {
			return
		}
		window, err := store.Context(r.Context(), sessionID, transcript.LatestContext)
		if errors.Is(err, transcript.ErrSessionNotFound) {
			writeSessionNotFound(w, sessionID)
			return
		}
		if err != nil {
			var unreadable *transcript.DecodeError
			if errors.As(err, &unreadable) {
				writeUnexpectedMessage(w, r, err, contextDecodeError)
			} else {
				writeUnexpected(w, r, err)
			}
			return
		}
		messages, err := projectContext(window)
		if err != nil {
			writeUnexpectedMessage(w, r, err, contextDecodeError)
			return
		}
		writeJSON(w, http.StatusOK, dataResponse[[]map[string]any]{messages})
	}
}

func projectContext(window transcript.ContextWindow) ([]map[string]any, error) {
	messages := make([]map[string]any, 0, len(window.Entries))
	for _, entry := range window.Entries {
		message, _, err := decodeContextMessage(entry)
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	if window.Kept == nil {
		return messages, nil
	}
	recent, err := retainedContextText(window.Kept)
	if err != nil {
		return nil, err
	}
	metadata := messages[0]["metadata"].(map[string]any)
	metadata["recent"] = recent
	return messages, nil
}

func retainedContextText(kept []transcript.Entry) (string, error) {
	var recent []string
	for _, entry := range kept {
		_, raw, err := decodeContextMessage(entry)
		if err != nil {
			return "", err
		}
		text, err := recentMessageText(raw)
		if err != nil {
			return "", fmt.Errorf("read retained transcript record %q: %w", entry.ID, err)
		}
		if text != "" {
			recent = append(recent, text)
		}
	}
	return strings.Join(recent, "\n\n"), nil
}

func decodeContextMessage(entry transcript.Entry) (map[string]any, json.RawMessage, error) {
	raw, err := projectHistoryEntry(entry, livePromptText{})
	if err != nil {
		return nil, nil, err
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err == nil {
		normalizeImportedMessage(value)
		value, err = decodeSessionWriteValue(sessionWriteSchema("Session.Message.Info"), value, "")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("decode context record %q: %w", entry.ID, err)
	}
	return value.(map[string]any), raw, nil
}
