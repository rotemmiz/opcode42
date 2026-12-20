package serverv2

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/transcript"
)

var historyMessageTypes = []string{
	"agent-switched", "model-switched", "location-switched", "user", "synthetic",
	"system", "skill", "shell", "assistant", "compaction", "idle",
}

const historyOrderError = `Expected "asc" | "desc"`

type historyQuery struct {
	limit int
	order *string
	kind  string
	token *string
}

func (q *historyQuery) read(raw string) *invalidRequestError {
	q.limit = defaultSessionLimit
	if value, reason := queryString(raw, "limit"); reason != "" {
		return invalidRequest("Query", "limit", reason)
	} else if value != nil {
		limit, ok := parseQueryInteger(*value)
		switch {
		case !ok:
			return invalidRequest("Query", "limit", "Expected an integer")
		case limit < 1:
			return invalidRequest("Query", "limit", "Expected a value greater than or equal to 1")
		case limit > 200:
			return invalidRequest("Query", "limit", "Expected a value less than or equal to 200")
		}
		q.limit = int(limit)
	}

	order, reason := queryString(raw, "order")
	if reason != "" || (order != nil && !validHistoryOrder(*order)) {
		return invalidRequest("Query", "order", historyOrderError)
	}
	token, reason := queryString(raw, "cursor")
	if reason != "" {
		return invalidRequest("Query", "cursor", reason)
	}
	kind, reason := queryString(raw, "type")
	if reason != "" || (kind != nil && !slices.Contains(historyMessageTypes, *kind)) {
		return invalidRequest("Query", "type", `Expected "`+strings.Join(historyMessageTypes, `" | "`)+`"`)
	}
	q.order, q.token = order, token
	if kind != nil {
		q.kind = *kind
	}
	return nil
}

func validHistoryOrder(order string) bool { return order == "asc" || order == "desc" }

type historyCursor struct {
	ID        string `json:"id"`
	Order     string `json:"order"`
	Direction string `json:"direction"`
}

func decodeHistoryCursor(encoded string) (historyCursor, error) {
	// OpenCode decodes message cursors using Buffer's Base64URL rules.
	// Padding ends the token and other bytes outside the alphabet are ignored.
	token, _, _ := strings.Cut(encoded, "=")
	token = strings.Map(func(char rune) rune {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '-', char == '_':
			return char
		case char == '+':
			return '-'
		case char == '/':
			return '_'
		default:
			return -1
		}
	}, token)
	if len(token)%4 == 1 {
		token = token[:len(token)-1]
	}
	object, err := decodeCursorObject(token)
	if err != nil {
		return historyCursor{}, err
	}
	id, order, direction := cursorString(object["id"]), cursorString(object["order"]), cursorString(object["direction"])
	if id == nil || !strings.HasPrefix(*id, "msg_") || order == nil || !validHistoryOrder(*order) ||
		direction == nil || (*direction != "next" && *direction != "previous") {
		return historyCursor{}, errInvalidCursor
	}
	return historyCursor{ID: *id, Order: *order, Direction: *direction}, nil
}

type historyPage struct {
	Data   []json.RawMessage `json:"data"`
	Cursor struct {
		Previous *string `json:"previous"`
		Next     *string `json:"next"`
	} `json:"cursor"`
}

func sessionHistoryHandler(store *transcript.Store, prompts *promptRuntime) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := sessionPathID(w, r)
		if !ok {
			return
		}
		var query historyQuery
		if invalid := query.read(r.URL.RawQuery); invalid != nil {
			writeJSON(w, http.StatusBadRequest, invalid)
			return
		}
		filter := transcript.Filter{Order: "desc", Type: query.kind, Limit: query.limit}
		if query.order != nil {
			filter.Order = *query.order
		}
		if query.token != nil && *query.token != "" {
			if query.order != nil {
				writeInvalidHistoryCursor(w, "Cursor cannot be combined with order")
				return
			}
			cursor, err := decodeHistoryCursor(*query.token)
			if err != nil {
				writeInvalidHistoryCursor(w, "Invalid cursor")
				return
			}
			filter.Order = cursor.Order
			filter.Anchor = &transcript.Anchor{ID: cursor.ID, Direction: cursor.Direction}
		}
		if prompts.writer.mediaRefs(r, id) {
			filter.Media = transcript.MediaRefs
		}
		live := prompts.liveText(id)
		entries, err := store.List(r.Context(), id, filter)
		if errors.Is(err, transcript.ErrSessionNotFound) {
			writeSessionNotFound(w, id)
			return
		}
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		page := historyPage{Data: make([]json.RawMessage, 0, len(entries))}
		for _, entry := range entries {
			raw, err := projectHistoryEntry(entry, live)
			if err != nil {
				writeUnexpected(w, r, err)
				return
			}
			page.Data = append(page.Data, raw)
		}
		if len(entries) != 0 {
			page.Cursor.Previous = encodeHistoryCursor(entries[0].ID, filter.Order, "previous")
			page.Cursor.Next = encodeHistoryCursor(entries[len(entries)-1].ID, filter.Order, "next")
		}
		writeJSON(w, http.StatusOK, page)
	}
}

func sessionMessageHandler(store *transcript.Store, prompts *promptRuntime) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID, ok := sessionPathID(w, r)
		if !ok {
			return
		}
		messageID, err := url.PathUnescape(chi.URLParam(r, "messageID"))
		if err != nil || !utf8.ValidString(messageID) {
			notFound(w, r)
			return
		}
		if !strings.HasPrefix(messageID, "msg_") {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "messageID", `Expected a string starting with "msg_"`))
			return
		}
		live := prompts.liveText(sessionID)
		filter := transcript.Filter{MessageID: messageID, Limit: 1}
		if prompts.writer.mediaRefs(r, sessionID) {
			filter.Media = transcript.MediaRefs
		}
		entries, err := store.List(r.Context(), sessionID, filter)
		switch {
		case errors.Is(err, transcript.ErrSessionNotFound):
			writeSessionNotFound(w, sessionID)
		case err != nil:
			writeUnexpected(w, r, err)
		case len(entries) == 0:
			writeMessageNotFound(w, sessionID, messageID)
		default:
			raw, err := projectHistoryEntry(entries[0], live)
			if err != nil {
				writeUnexpected(w, r, err)
				return
			}
			writeJSON(w, http.StatusOK, dataResponse[json.RawMessage]{Data: raw})
		}
	}
}

func writeMessageNotFound(w http.ResponseWriter, sessionID, messageID string) {
	writeJSON(w, http.StatusNotFound, struct {
		apiError
		SessionID string `json:"sessionID"`
		MessageID string `json:"messageID"`
	}{apiError{Tag: "MessageNotFoundError", Message: "Message not found: " + messageID}, sessionID, messageID})
}

func projectHistoryEntry(entry transcript.Entry, live livePromptText) (json.RawMessage, error) {
	raw := entry.Native
	if entry.Legacy != nil {
		var err error
		raw, err = transcript.ProjectLegacy(*entry.Legacy, entry.LegacyPartTimes)
		if err != nil {
			return nil, fmt.Errorf("project transcript entry %q: %w", entry.ID, err)
		}
	}
	if entry.Type == "assistant" && entry.ID == live.messageID && live.text != "" {
		raw = overlayLivePromptText(raw, live)
	}
	return raw, nil
}

func writeInvalidHistoryCursor(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusBadRequest, apiError{Tag: "InvalidCursorError", Message: message})
}

// JavaScript emits line separators literally. Match escaped backslash pairs
// first so textual escape sequences in strings remain intact.
var jsonLineSeparators = strings.NewReplacer(
	"\\\\", "\\\\",
	"\\u2028", "\u2028",
	"\\u2029", "\u2029",
)

func compactJavaScriptJSON(value any) ([]byte, error) {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return []byte(jsonLineSeparators.Replace(strings.TrimSuffix(encoded.String(), "\n"))), nil
}

func encodeHistoryCursor(id, order, direction string) *string {
	encoded, _ := compactJavaScriptJSON(historyCursor{ID: id, Order: order, Direction: direction})
	token := base64.RawURLEncoding.EncodeToString(encoded)
	return &token
}

// History reads can see in-flight deltas. Only completed spans are projected
// to SQLite, so a passive reopen preserves the committed transcript prefix.
func overlayLivePromptText(record json.RawMessage, live livePromptText) json.RawMessage {
	var row map[string]any
	if err := json.Unmarshal(record, &row); err != nil {
		return record
	}
	content, ok := row["content"].([]any)
	if !ok || live.index >= len(content) {
		return record
	}
	part, ok := content[live.index].(map[string]any)
	if !ok {
		return record
	}
	if persisted, _ := part["text"].(string); len(persisted) >= len(live.text) {
		return record
	}
	part["text"] = live.text
	wire, err := json.Marshal(row)
	if err != nil {
		return record
	}
	return wire
}
