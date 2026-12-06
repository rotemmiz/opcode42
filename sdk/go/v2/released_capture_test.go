package v2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
)

func TestReleasedBootstrapCapture(t *testing.T) {
	fixture, err := os.ReadFile("../../../conformance/rewrite/fixtures/tui-bootstrap-v2.4.5.json")
	if err != nil {
		t.Fatal(err)
	}
	var capture struct {
		Oracle string `json:"oracle"`
		Probes []struct {
			Name        string          `json:"name"`
			Method      string          `json:"method"`
			Path        string          `json:"path"`
			Status      int             `json:"status"`
			MediaType   string          `json:"media_type"`
			RequestBody json.RawMessage `json:"request_body"`
			Body        json.RawMessage `json:"body"`
			Event       json.RawMessage `json:"event"`
		} `json:"probes"`
	}
	if err := json.Unmarshal(fixture, &capture); err != nil || capture.Oracle != "v2.4.5" {
		t.Fatalf("invalid capture, oracle=%q, err=%v", capture.Oracle, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read fixture request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		user, password, authorized := request.BasicAuth()
		authorized = authorized && user == "opencode" && password == "fixture-password"
		for _, probe := range capture.Probes {
			path, err := url.ParseRequestURI(probe.Path)
			if err != nil {
				t.Errorf("parse captured path %q: %v", probe.Path, err)
				continue
			}
			if request.Method != probe.Method || request.URL.Path != path.Path ||
				request.URL.Query().Encode() != path.Query().Encode() || authorized != (probe.Status != http.StatusUnauthorized) {
				continue
			}
			var compact bytes.Buffer
			if len(probe.RequestBody) > 0 {
				if err := json.Compact(&compact, probe.RequestBody); err != nil {
					t.Errorf("invalid captured request body for %s: %v", probe.Name, err)
					continue
				}
			}
			if !bytes.Equal(compact.Bytes(), body) {
				continue
			}
			w.Header().Set("Content-Type", probe.MediaType)
			w.WriteHeader(probe.Status)
			if len(probe.Event) > 0 {
				compact.Reset()
				if err := json.Compact(&compact, probe.Event); err != nil {
					t.Errorf("invalid captured event %s: %v", probe.Name, err)
					return
				}
				_, _ = fmt.Fprintf(w, "data: %s\n\n", compact.Bytes())
				return
			}
			_, _ = w.Write(probe.Body)
			return
		}
		t.Errorf("request absent from released capture: %s %s body=%q", request.Method, request.URL, body)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	ctx := t.Context()
	client, err := New(server.URL, Options{Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.Info(ctx)
	if err != nil || info.Version != "2.4.5" || info.Capabilities == nil || !info.Capabilities.PersistentPTY {
		t.Fatalf("Info = %+v, %v", info, err)
	}
	unauthorized, err := New(server.URL, Options{Password: "wrong-password"})
	if err != nil {
		t.Fatal(err)
	}
	var httpErr *HTTPError
	if _, err := unauthorized.Info(ctx); !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Info with wrong password = %v", err)
	}
	stream, err := client.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if event, err := stream.Recv(); err != nil || event.Type != "server.connected" || event.ID != "evt_tui_connected" {
		t.Fatalf("first event = %+v, %v", event, err)
	}

	directory := "/fixture/TUI project λ/nested scope + λ"
	location, err := client.Location(ctx, directory)
	if err != nil || location.Directory != directory || location.Project.ID != "tui_fixture_project" {
		t.Fatalf("Location = %+v, %v", location, err)
	}
	sessions, err := client.Sessions(ctx, SessionFilter{Directory: directory, Limit: 2})
	if err != nil || len(sessions.Data) != 2 || sessions.Data[0].Time.Archived == nil || sessions.Data[1].ParentID == "" {
		t.Fatalf("first sessions page = %+v, %v", sessions, err)
	}
	sessions, err = client.Sessions(ctx, SessionFilter{Cursor: sessions.Cursor.Next})
	if err != nil || len(sessions.Data) != 2 || sessions.Data[1].ID != "ses_tui_source" {
		t.Fatalf("next sessions page = %+v, %v", sessions, err)
	}
	archived := false
	sessions, err = client.Sessions(ctx, SessionFilter{Directory: directory, Limit: 1, RootOnly: true, Archived: &archived})
	if err != nil || len(sessions.Data) != 1 || sessions.Data[0].ID != "ses_tui_recent" {
		t.Fatalf("continue root = %+v, %v", sessions, err)
	}
	const source = "ses_tui_source"
	session, err := client.Session(ctx, source)
	if err != nil || session.ID != source || session.Location.Directory != directory {
		t.Fatalf("session = %+v, %v", session, err)
	}
	messages, err := client.Messages(ctx, source, MessageFilter{Limit: 2})
	if err != nil || len(messages.Data) != 2 || messages.Data[0].Type != "assistant" ||
		len(messages.Data[0].Content) != 2 || messages.Data[1].Text != "Second fixture prompt" {
		t.Fatalf("newer messages = %+v, %v", messages, err)
	}
	messages, err = client.Messages(ctx, source, MessageFilter{Cursor: messages.Cursor.Next})
	if err != nil || len(messages.Data) != 2 || messages.Data[1].Text != "First fixture prompt" {
		t.Fatalf("older messages = %+v, %v", messages, err)
	}
	for _, check := range []struct {
		before, id, mode, boundary string
		messages                   int
	}{
		{"", "ses_tui_full_fork", "through", "msg_tui_source_04", 4},
		{"msg_tui_source_03", "ses_tui_anchored_fork", "before", "msg_tui_source_03", 2},
	} {
		fork, err := client.Fork(ctx, source, check.before)
		if err != nil || fork.ID != check.id || fork.Fork == nil || fork.Fork.SessionID != source ||
			fork.Fork.Boundary.Type != check.mode || fork.Fork.Boundary.MessageID != check.boundary {
			t.Fatalf("fork (before=%q) = %+v, %v", check.before, fork, err)
		}
		stored, err := client.Session(ctx, fork.ID)
		if err != nil || stored.Fork == nil || *stored.Fork != *fork.Fork {
			t.Fatalf("stored fork = %+v, %v", stored, err)
		}
		// A cursor-free ascending history call is absent from the capture, whose fork
		// history probe uses the server defaults. The first bootstrap page is tested above.
		var history Page[Message]
		err = client.json(ctx, http.MethodGet, nil, nil, &history, "api", "session", fork.ID, "message")
		if err != nil || len(history.Data) != check.messages || history.Data[len(history.Data)-1].Text != "First fixture prompt" {
			t.Fatalf("fork history = %+v, %v", history, err)
		}
	}
}
