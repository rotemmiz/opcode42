package serverv2

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/session"
)

const invalidSessionID = `Expected a string starting with "ses"`

type sessionReadInfo struct {
	ID          string          `json:"id"`
	ParentID    string          `json:"parentID,omitempty"`
	Fork        *session.V2Fork `json:"fork,omitempty"`
	ProjectID   string          `json:"projectID"`
	Agent       *string         `json:"agent,omitempty"`
	Model       *sessionModel   `json:"model,omitempty"`
	Cost        float64         `json:"cost"`
	Tokens      session.Tokens  `json:"tokens"`
	Time        sessionReadTime `json:"time"`
	Title       *string         `json:"title,omitempty"`
	Subpath     string          `json:"subpath,omitempty"`
	Location    sessionLocation `json:"location"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	Permissions json.RawMessage `json:"permissions,omitempty"`
	Outcome     *string         `json:"outcome,omitempty"`
	Revert      json.RawMessage `json:"revert,omitempty"`
}

type sessionReadTime struct {
	Created  json.Number  `json:"created"`
	Updated  int64        `json:"updated"`
	Archived *json.Number `json:"archived,omitempty"`
	Busy     *float64     `json:"busy,omitempty"`
	Idle     *float64     `json:"idle,omitempty"`
	Viewed   *float64     `json:"viewed,omitempty"`
}

type sessionLocation = session.V2Location

type sessionModel struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Variant    string `json:"variant"`
}

func nativeSessionVariant(row session.ReadRow) string {
	if row.Native != nil && row.Native.Variant != nil {
		return *row.Native.Variant
	}
	return "default"
}

func nativeSession(row session.ReadRow) sessionReadInfo {
	info := sessionReadInfo{
		ID: row.ID, ParentID: row.ParentID, ProjectID: row.ProjectID,
		Cost: row.Cost, Tokens: row.Tokens, Title: &row.Title, Subpath: row.Path,
		Time:     sessionReadTime{Created: json.Number(strconv.FormatInt(row.Time.Created, 10)), Updated: row.Time.Updated},
		Location: sessionLocation{Directory: row.Directory},
	}
	if row.HasAgent {
		info.Agent = &row.Agent
	}
	if row.HasModel {
		info.Model = &sessionModel{ID: row.ModelID, ProviderID: row.ProviderID, Variant: nativeSessionVariant(row)}
	}
	if row.Time.Archived != nil {
		archived := json.Number(strconv.FormatInt(*row.Time.Archived, 10))
		info.Time.Archived = &archived
	}
	if fields := row.Native; fields != nil {
		if !fields.TitlePresent && row.Title == "" {
			info.Title = nil
		}
		info.Metadata, info.Permissions, info.Outcome = fields.Metadata, fields.Permissions, fields.Outcome
		info.Fork, info.Revert = fields.Fork, fields.Revert
		info.Time.Busy, info.Time.Idle, info.Time.Viewed = fields.Busy, fields.Idle, fields.Viewed
		// Keep millisecond integers in decimal form for clients with Long fields.
		if fields.Created != nil {
			info.Time.Created = json.Number(strconv.FormatFloat(*fields.Created, 'f', -1, 64))
		}
		if fields.Archived != nil {
			archived := json.Number(strconv.FormatFloat(*fields.Archived, 'f', -1, 64))
			info.Time.Archived = &archived
		}
	}
	return info
}

type sessionListPage struct {
	Data   []sessionReadInfo `json:"data"`
	Cursor struct {
		Previous *string `json:"previous"`
		Next     *string `json:"next"`
	} `json:"cursor"`
}

func sessionListHandler(store *session.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var query sessionListQuery
		if invalid := query.read(r.URL.RawQuery); invalid != nil {
			writeJSON(w, http.StatusBadRequest, invalid)
			return
		}
		scope := query.scope
		var anchor *session.ReadAnchor
		if query.cursor != nil {
			cursor, err := decodeSessionCursor(*query.cursor)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, apiError{Tag: "InvalidCursorError", Message: "Invalid cursor"})
				return
			}
			scope = cursor.sessionScope
			anchor = &session.ReadAnchor{ID: cursor.Anchor.ID, Time: *cursor.Anchor.Time, Direction: cursor.Anchor.Direction}
		}
		filter, err := scope.readFilter(query.limit, anchor)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		rows, err := store.ListV2(r.Context(), filter)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		page := sessionListPage{Data: make([]sessionReadInfo, 0, len(rows))}
		for _, row := range rows {
			page.Data = append(page.Data, nativeSession(row))
		}
		if len(rows) != 0 {
			cursorScope := scope.cursorScope()
			page.Cursor.Previous = encodeSessionCursor(cursorScope, rows[0], "previous")
			page.Cursor.Next = encodeSessionCursor(cursorScope, rows[len(rows)-1], "next")
		}
		writeJSON(w, http.StatusOK, page)
	}
}

func encodeSessionCursor(scope sessionScope, row session.ReadRow, direction string) *string {
	// Native cursors use JSON numbers for timestamps.
	timestamp := float64(row.Time.Updated)
	encoded, _ := json.Marshal(sessionCursor{
		sessionScope: scope,
		Anchor:       sessionCursorAnchor{ID: row.ID, Time: &timestamp, Direction: direction},
	})
	token := base64.RawURLEncoding.EncodeToString(encoded)
	return &token
}

func validSessionID(id string) bool { return strings.HasPrefix(id, "ses") }

func sessionPathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := url.PathUnescape(chi.URLParam(r, "sessionID"))
	if err != nil || !utf8.ValidString(id) {
		notFound(w, r)
		return "", false
	}
	if !validSessionID(id) {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "sessionID", invalidSessionID))
		return "", false
	}
	return id, true
}

func fieldSessionPathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := url.PathUnescape(chi.URLParam(r, "sessionID"))
	if err != nil || !utf8.ValidString(id) {
		notFound(w, r)
		return "", false
	}
	if !validSessionID(id) {
		writeInvalidSessionID(w)
		return "", false
	}
	return id, true
}

func writeInvalidSessionID(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, struct {
		apiError
		Field string `json:"field"`
	}{apiError{Tag: "InvalidRequestError", Message: "Invalid session ID"}, "sessionID"})
}

func writeSessionNotFound(w http.ResponseWriter, id string) {
	writeJSON(w, http.StatusNotFound, struct {
		apiError
		SessionID string `json:"sessionID"`
	}{
		apiError:  apiError{Tag: "SessionNotFoundError", Message: "Session not found: " + id},
		SessionID: id,
	})
}

func sessionGetHandler(store *session.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := sessionPathID(w, r)
		if !ok {
			return
		}
		row, err := store.GetV2(r.Context(), id)
		switch {
		case errors.Is(err, session.ErrNotFound):
			writeSessionNotFound(w, id)
		case err != nil:
			writeUnexpected(w, r, err)
		default:
			writeSession(w, row)
		}
	}
}

func writeSession(w http.ResponseWriter, row session.ReadRow) {
	writeJSON(w, http.StatusOK, struct {
		Data sessionReadInfo `json:"data"`
	}{Data: nativeSession(row)})
}

type activeSession struct {
	Type string `json:"type"`
}

func sessionActiveHandler(runs *runstate.RunState, prompts *promptRuntime) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		ids := append(runs.ActiveSessions(), prompts.activeSessions()...)
		data := make(map[string]activeSession, len(ids))
		for _, id := range ids {
			data[id] = activeSession{Type: "running"}
		}
		writeJSON(w, http.StatusOK, struct {
			Data map[string]activeSession `json:"data"`
		}{Data: data})
	}
}
