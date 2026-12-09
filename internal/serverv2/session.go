package serverv2

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/session"
)

const invalidSessionID = `Expected a string starting with "ses"`

type sessionReadInfo struct {
	ID        string          `json:"id"`
	ParentID  string          `json:"parentID,omitempty"`
	ProjectID string          `json:"projectID"`
	Agent     *string         `json:"agent,omitempty"`
	Model     *sessionModel   `json:"model,omitempty"`
	Cost      float64         `json:"cost"`
	Tokens    session.Tokens  `json:"tokens"`
	Time      sessionReadTime `json:"time"`
	Title     string          `json:"title"`
	Subpath   string          `json:"subpath,omitempty"`
	Location  sessionLocation `json:"location"`
}

type sessionReadTime struct {
	Created  int64  `json:"created"`
	Updated  int64  `json:"updated"`
	Archived *int64 `json:"archived,omitempty"`
}

type sessionLocation struct {
	Directory string `json:"directory"`
}

type sessionModel struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Variant    string `json:"variant"`
}

func nativeSession(row session.ReadRow) sessionReadInfo {
	info := sessionReadInfo{
		ID: row.ID, ParentID: row.ParentID, ProjectID: row.ProjectID,
		Cost: row.Cost, Tokens: row.Tokens, Title: row.Title, Subpath: row.Path,
		Time:     sessionReadTime{Created: row.Time.Created, Updated: row.Time.Updated, Archived: row.Time.Archived},
		Location: sessionLocation{Directory: row.Directory},
	}
	if row.HasAgent {
		info.Agent = &row.Agent
	}
	if row.HasModel {
		info.Model = &sessionModel{ID: row.ModelID, ProviderID: row.ProviderID, Variant: "default"}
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
			writeJSON(w, http.StatusOK, struct {
				Data sessionReadInfo `json:"data"`
			}{Data: nativeSession(row)})
		}
	}
}

type activeSession struct {
	Type string `json:"type"`
}

func sessionActiveHandler(runs *runstate.RunState) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		ids := runs.ActiveSessions()
		data := make(map[string]activeSession, len(ids))
		for _, id := range ids {
			data[id] = activeSession{Type: "running"}
		}
		writeJSON(w, http.StatusOK, struct {
			Data map[string]activeSession `json:"data"`
		}{Data: data})
	}
}
