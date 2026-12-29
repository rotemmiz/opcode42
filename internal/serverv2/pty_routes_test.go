//go:build unix

package serverv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/pty"
)

func TestNativePTYViewportRetentionAndEvents(t *testing.T) {
	cwd := t.TempDir()
	nested := filepath.Join(cwd, "nested λ")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	feed := newEventFeed(nil)
	subscriber := feed.subscribe(nil)
	defer feed.unsubscribe(subscriber)
	routes := newPTYRoutes(cwd, feed)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := routes.close(ctx); err != nil {
			t.Error(err)
		}
	}()
	mux := chi.NewRouter()
	mux.Use(routeEscapedPath)
	mux.Get("/api/pty", routes.list)
	mux.Post("/api/pty", routes.create)
	mux.Get("/api/pty/{ptyID}", routes.get)
	mux.Put("/api/pty/{ptyID}", routes.update)
	mux.Delete("/api/pty/{ptyID}", routes.remove)

	req := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			request.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("%s %s returned %d %s, want %d", method, path, response.Code, response.Body, status)
		}
		return response
	}
	event := func(kind string) wireEvent {
		t.Helper()
		select {
		case frame := <-subscriber.frames:
			encoded := strings.TrimSpace(strings.TrimPrefix(string(frame), "data: "))
			var parsed wireEvent
			if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
				t.Fatal(err)
			}
			if parsed.Type != kind || parsed.Location == nil || parsed.Location.Directory != cwd || parsed.Durable != nil {
				t.Fatalf("expected volatile %s at %q, got %s", kind, cwd, frame)
			}
			return parsed
		case <-time.After(4 * time.Second):
			t.Fatalf("missing %s event", kind)
			return wireEvent{}
		}
	}
	requestBody, err := json.Marshal(pty.CreateInput{
		Command: "/bin/sh", Cwd: "nested λ", Title: "Initial terminal",
		Args: []string{"-c", "printf '%s:%s\\n' \"$TERM\" \"$OPENCODE_TERMINAL\" > environment; stty size > initial; " +
			"while [ ! -f resized ]; do sleep 0.02; done; stty size > final; exit 7"},
		Env: map[string]string{"TERM": "other", "OPENCODE_TERMINAL": "other"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var created ptyResponse[pty.Info]
	createdResponse := req("POST", "/api/pty", string(requestBody), http.StatusOK)
	if err := json.Unmarshal(createdResponse.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	info := created.Data
	if info.Status != "running" || info.Cwd != "nested λ" || info.ExitCode != nil || created.Location.Directory != cwd {
		t.Fatalf("unexpected creation info: %+v", created)
	}
	event("pty.created")
	path := "/api/pty/" + info.ID
	scope := "?" + url.Values{"location[directory]": {nested}}.Encode()
	req("GET", path+scope, "", http.StatusNotFound)
	req("DELETE", path+scope, "", http.StatusNotFound)

	expectTerminalFile(t, filepath.Join(nested, "environment"), "xterm-256color:1")
	expectTerminalFile(t, filepath.Join(nested, "initial"), "24 80")
	req("PUT", path, `{"title":"Changed terminal","size":{"rows":31,"cols":93}}`, http.StatusOK)
	event("pty.updated")
	req("PUT", path, `{"title":""}`, http.StatusOK)
	event("pty.updated")
	if err := os.WriteFile(filepath.Join(nested, "resized"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exit := event("pty.exited")
	if got := exit.Data.(map[string]any)["exitCode"]; got != float64(7) {
		t.Fatalf("exit event code = %v", got)
	}
	expectTerminalFile(t, filepath.Join(nested, "final"), "31 93")
	var retained ptyResponse[[]pty.Info]
	list := req("GET", "/api/pty", "", http.StatusOK)
	if err := json.Unmarshal(list.Body.Bytes(), &retained); err != nil {
		t.Fatal(err)
	}
	if len(retained.Data) != 1 || retained.Data[0].Status != "exited" ||
		retained.Data[0].ExitCode == nil || *retained.Data[0].ExitCode != 7 ||
		retained.Data[0].Title != "Changed terminal" {
		t.Fatalf("unexpected retained terminal list: %s", list.Body)
	}
	req("DELETE", path, "", http.StatusNoContent)
	event("pty.deleted")
	req("DELETE", path, "", http.StatusNotFound)
}

func expectTerminalFile(t *testing.T, path, expected string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		body, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(body)) == expected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s got %q, %v; want %q", path, body, err, expected)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNativePTYWireValidation(t *testing.T) {
	for _, tc := range []struct {
		schema string
		body   string
		want   string
	}{
		{"ptyCreate", "", "Expected object"},
		{"ptyCreate", `{"env":{"TEST":8}}`, "Expected string\n  at [\"env\"][\"TEST\"]"},
		{"ptyCreate", `{"args":["ok",null]}`, "Expected string\n  at [\"args\"][1]"},
		{"ptyUpdate", `{"size":{"rows":0,"cols":80}}`, "Expected a value greater than 0\n  at [\"size\"][\"rows\"]"},
		{"ptyUpdate", `{"size":{"rows":null,"cols":80}}`, "Expected number\n  at [\"size\"][\"rows\"]"},
		{"ptyUpdate", `{"size":{"rows":2,"cols":4.5}}`, "Expected an integer\n  at [\"size\"][\"cols\"]"},
		{"ptyUpdate", `{"size":{"rows":9007199254740992,"cols":80}}`, "Expected an integer\n  at [\"size\"][\"rows\"]"},
	} {
		req := httptest.NewRequest("POST", "/api/pty", strings.NewReader(tc.body))
		response := httptest.NewRecorder()
		var valid map[string]any
		if readNativePTYBody(response, req, tc.schema, &valid) {
			t.Fatalf("accepted invalid %s payload %s", tc.schema, tc.body)
		}
		var got invalidRequestError
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusBadRequest || got.Kind != "Payload" || got.Message != tc.want {
			t.Errorf("%s %s: got %d %s, want %q", tc.schema, tc.body, response.Code, response.Body, tc.want)
		}
	}
}
