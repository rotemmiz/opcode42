package serverv2

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

func TestSessionMutationRequestContract(t *testing.T) {
	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	handler, err := New(Options{
		Cwd: dir, Address: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)},
		Projects: project.NewCatalog(db), Sessions: session.NewStore(db),
		Runs: runstate.New(), Transcript: transcript.NewStore(db),
	})
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, path, media, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if media != "" {
			req.Header.Set("Content-Type", media)
		}
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: HTTP %d, want %d. Body %s", method, path, rec.Code, status, rec.Body)
		}
		if status == http.StatusNoContent && rec.Body.Len() != 0 {
			t.Fatalf("%s %s: 204 body = %q", method, path, rec.Body.String())
		}
		return rec
	}
	const (
		api       = "/api/session"
		root      = api + "/ses_mutation"
		child     = api + "/ses_mutation_child"
		jsonMedia = "application/json"
	)

	call(http.MethodPost, api, jsonMedia, `{"id":"ses_mutation","title":"Initial","metadata":{"a":1}}`, http.StatusOK)
	call(http.MethodPost, api, jsonMedia, `{"id":"ses_mutation_child","parentID":"ses_mutation"}`, http.StatusOK)
	got := call(http.MethodPatch, api+"/bad", "text/plain", `{"title":false}`, http.StatusBadRequest)
	assertWriteJSON(t, got.Body.Bytes(), `{"_tag":"InvalidRequestError","message":"Expected a string starting with \"ses\"\n  at [\"sessionID\"]","kind":"Params"}`)
	got = call(http.MethodPatch, api+"/ses_missing", jsonMedia, `{"title":false}`, http.StatusBadRequest)
	assertWriteJSON(t, got.Body.Bytes(), `{"_tag":"InvalidRequestError","message":"Expected string | null\n  at [\"title\"]","kind":"Payload"}`)
	call(http.MethodPatch, api+"/ses_missing", jsonMedia, `{}`, http.StatusNotFound)
	call(http.MethodPatch, root, "text/plain", `{}`, http.StatusUnsupportedMediaType)
	for _, body := range []string{"", "null", "[]"} {
		got = call(http.MethodPatch, root, jsonMedia, body, http.StatusBadRequest)
		assertWriteJSON(t, got.Body.Bytes(), `{"_tag":"InvalidRequestError","message":"Expected object","kind":"Payload"}`)
	}
	before := call(http.MethodGet, root, "", "", http.StatusOK)
	call(http.MethodPatch, root, jsonMedia, `{"title":null,"metadata":null,"permissions":null,"archived":null,"extra":1}`, http.StatusNoContent)
	call(http.MethodPatch, root, jsonMedia, `{"title":""}`, http.StatusNoContent)
	after := call(http.MethodGet, root, "", "", http.StatusOK)
	assertWriteJSON(t, after.Body.Bytes(), before.Body.String())

	call(http.MethodPatch, root, jsonMedia, `{
		"archived":true,"permissions":[{"action":"read","resource":"*","effect":"allow","extra":1}],
		"metadata":{"nested":[null,2]},"title":"Renamed"
	}`, http.StatusNoContent)
	var gotSession struct {
		Data sessionReadInfo `json:"data"`
	}
	got = call(http.MethodGet, root, "", "", http.StatusOK)
	if err := json.Unmarshal(got.Body.Bytes(), &gotSession); err != nil {
		t.Fatal(err)
	}
	data := gotSession.Data
	if data.Title == nil || *data.Title != "Renamed" || data.Time.Archived == nil {
		t.Fatalf("patched session response %s", got.Body)
	}
	if archivedAt, err := data.Time.Archived.Int64(); err != nil || archivedAt != data.Time.Updated {
		t.Fatalf("patched session response %s", got.Body)
	}
	assertWriteJSON(t, data.Metadata, `{"nested":[null,2]}`)
	assertWriteJSON(t, data.Permissions, `[{"action":"read","resource":"*","effect":"allow"}]`)
	call(http.MethodPatch, root, jsonMedia, `{"archived":false,"metadata":{},"permissions":[]}`, http.StatusNoContent)
	got = call(http.MethodGet, root, "", "", http.StatusOK)
	gotSession.Data = sessionReadInfo{}
	if err := json.Unmarshal(got.Body.Bytes(), &gotSession); err != nil {
		t.Fatal(err)
	}
	if gotSession.Data.Time.Archived != nil {
		t.Fatalf("restored session response %s", got.Body)
	}
	assertWriteJSON(t, gotSession.Data.Metadata, `{}`)
	assertWriteJSON(t, gotSession.Data.Permissions, `[]`)

	call(http.MethodDelete, root, "", "", http.StatusNoContent)
	got = call(http.MethodDelete, root, "", "", http.StatusNotFound)
	assertWriteJSON(t, got.Body.Bytes(), `{"_tag":"SessionNotFoundError","message":"Session not found: ses_mutation","sessionID":"ses_mutation"}`)
	call(http.MethodGet, child, "", "", http.StatusNotFound)
}

func TestSessionMutationReleasesLockBeforeResponse(t *testing.T) {
	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	writer := sessionWriter{sessions: session.NewStore(db), events: newEventFeed(nil), mutations: &sync.Mutex{}}
	row, err := writer.sessions.Create(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Patch("/api/session/{sessionID}", writer.update)
	router.Delete("/api/session/{sessionID}", writer.remove)

	for _, tc := range []struct {
		method string
		body   string
		status int
	}{
		{http.MethodPatch, `{"title":"Renamed"}`, http.StatusNoContent},
		{http.MethodDelete, "", http.StatusNoContent},
		{http.MethodPatch, `{"title":"Missing"}`, http.StatusNotFound},
		{http.MethodDelete, "", http.StatusNotFound},
	} {
		rec := &mutationLockRecorder{ResponseRecorder: httptest.NewRecorder(), lock: writer.mutations, t: t}
		req := httptest.NewRequest(tc.method, "/api/session/"+row.ID, strings.NewReader(tc.body))
		router.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s returned %d, want %d", tc.method, rec.Code, tc.status)
		}
	}
}

type mutationLockRecorder struct {
	*httptest.ResponseRecorder
	lock *sync.Mutex
	t    *testing.T
}

func (rec *mutationLockRecorder) WriteHeader(code int) {
	if rec.lock.TryLock() {
		rec.lock.Unlock()
	} else {
		rec.t.Errorf("mutation mutex held while writing HTTP %d", code)
	}
	rec.ResponseRecorder.WriteHeader(code)
}
