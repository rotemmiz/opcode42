//go:build unix

package serverv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/v2shell"
)

func TestShellCreatePayloadUsesPinnedNumericBounds(t *testing.T) {
	for _, tc := range []struct {
		body string
		want string
	}{
		{`{}`, "Missing key\n  at [\"command\"]"},
		{`{"command":"true","timeout":"5"}`, "Expected number\n  at [\"timeout\"]"},
		{`{"command":"true","timeout":1.25}`, "Expected an integer\n  at [\"timeout\"]"},
		{`{"command":"true","timeout":9007199254740992}`, "Expected an integer\n  at [\"timeout\"]"},
		{`{"command":"true","timeout":-1}`, "Expected a value greater than or equal to 0\n  at [\"timeout\"]"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/shell", strings.NewReader(tc.body))
		response := httptest.NewRecorder()
		if _, ok := readShellCreate(response, req); ok {
			t.Fatalf("accepted invalid shell payload %s", tc.body)
		}
		var body invalidRequestError
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusBadRequest || body.Tag != "InvalidRequestError" ||
			body.Kind != "Payload" || body.Message != tc.want {
			t.Errorf("request %s returned %d %s", tc.body, response.Code, response.Body)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/shell",
		strings.NewReader(`{"command":"true","timeout":1e3,"metadata":{"hello":{"world":true}},"extra":123}`))
	if input, ok := readShellCreate(httptest.NewRecorder(), req); !ok || input.Timeout != 1000 ||
		input.Metadata["hello"].(map[string]any)["world"] != true {
		t.Fatalf("failed to decode valid shell payload: %+v", input)
	}
}

func TestShellOutputValidatesDecimalEncoding(t *testing.T) {
	for _, tc := range []struct {
		query string
		value int64
		issue string
	}{
		{"", 65536, ""},
		{"limit=0", 0, ""},
		{"limit=01", 1, ""},
		{"limit=%2B1.0e1", 10, ""},
		{"limit=9007199254740991", 9007199254740991, ""},
		{"limit=1e-1", 0, "Expected an integer"},
		{"limit=9007199254740992", 0, "Expected an integer"},
		{"limit=-1", 0, "Expected a value greater than or equal to 0"},
		{"limit=0x10", 0, "Expected a string representing a finite number"},
		{"limit=1e+1", 0, "Expected a string representing a finite number"},
		{"limit=1.", 0, "Expected a string representing a finite number"},
		{"limit=", 0, "Expected a string representing a finite number"},
		{"limit=1&limit=1", 0, "Expected string"},
	} {
		value, invalid := shellOutputNumber(tc.query, "limit", defaultShellOutputLimit)
		if tc.issue == "" {
			if invalid != nil || value != tc.value {
				t.Errorf("%q decoded as %d, %v", tc.query, value, invalid)
			}
		} else if invalid == nil || invalid.Kind != "Query" || invalid.Message != tc.issue+"\n  at [\"limit\"]" {
			t.Errorf("%q decoded error %v, want %q", tc.query, invalid, tc.issue)
		}
	}
}

func TestShellRouteDeletionEmitsOneScopedEvent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"shell":"/bin/sh"}`)
	cwd, other := t.TempDir(), t.TempDir()
	feed := newEventFeed(nil)
	sub := feed.subscribe(nil)
	defer feed.unsubscribe(sub)
	manager, err := v2shell.NewManager(filepath.Join(t.TempDir(), "shell"), func(directory string, info v2shell.Info) {
		feed.publishVolatile("shell.exited", directory, map[string]any{"id": info.ID, "status": info.Status})
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := manager.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	routes := shellRoutes{manager: manager, events: feed, cwd: cwd}
	mux := chi.NewRouter()
	mux.Post("/api/shell", routes.create)
	mux.Get("/api/shell/{id}", routes.get)
	mux.Delete("/api/shell/{id}", routes.remove)

	call := func(method, route, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(method, route, strings.NewReader(body)))
		if response.Code != status {
			t.Fatalf("%s %s returned %d %s, want %d", method, route, response.Code, response.Body, status)
		}
		return response
	}
	recv := func(kind string) {
		t.Helper()
		select {
		case frame := <-sub.frames:
			encoded := strings.TrimSpace(strings.TrimPrefix(string(frame), "data: "))
			var event wireEvent
			if err := json.Unmarshal([]byte(encoded), &event); err != nil {
				t.Fatal(err)
			}
			if event.Type != kind || event.Location == nil || event.Location.Directory != cwd || event.Durable != nil {
				t.Fatalf("expected volatile %s at %q, got %s", kind, cwd, frame)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("missing %s", kind)
		}
	}
	response := call(http.MethodPost, "/api/shell", `{"command":"sleep 30"}`, http.StatusOK)
	var created shellResponse[v2shell.Info]
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	recv("shell.created")
	if created.Data.Shell != "/bin/sh" || created.Data.Status != v2shell.Running {
		t.Fatalf("wrong admission snapshot: %+v", created)
	}
	path := "/api/shell/" + created.Data.ID
	query := url.Values{"location[directory]": {other}}.Encode()
	call(http.MethodDelete, path+"?"+query, "", http.StatusNoContent)
	call(http.MethodGet, path, "", http.StatusOK)
	call(http.MethodDelete, path, "", http.StatusNoContent)
	recv("shell.exited")
	recv("shell.deleted")
	call(http.MethodDelete, path, "", http.StatusNoContent)
	call(http.MethodGet, path, "", http.StatusNotFound)
	select {
	case frame := <-sub.frames:
		t.Fatalf("unexpected event on idempotent delete: %s", frame)
	default:
	}
}
