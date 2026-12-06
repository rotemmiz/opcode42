package v2

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const fixtureInfo = `{"version":"2.4.5","pid":17,"urls":[],"paths":{"tmp":"/tmp"},"capabilities":{"persistentPty":true}}`

func TestBootstrapUsesNativePathsAndOpaqueCursors(t *testing.T) {
	const directory = "/workspace/with space + λ"
	const cursor = "next=+/literal"
	const sessionID = "ses_primary"
	const messageID = "msg_prior"
	ctx := t.Context()

	type seen struct{ method, path, query, body string }
	requests := make(chan seen, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if user, password, ok := req.BasicAuth(); !ok || user != "opencode" || password != "fixture-password" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.Header.Get("Accept") != "application/json" {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		body, _ := io.ReadAll(req.Body)
		requests <- seen{req.Method, req.URL.Path, req.URL.Query().Encode(), string(body)}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch req.URL.Path {
		case "/reverse/proxy/api/info":
			_, _ = io.WriteString(w, fixtureInfo)
		case "/reverse/proxy/api/location":
			_, _ = io.WriteString(w, `{"directory":"/workspace/with space + λ","project":{"id":"project_fixture","directory":"/workspace","canonical":"/workspace"}}`)
		case "/reverse/proxy/api/session":
			_, _ = io.WriteString(w, `{"data":[{"id":"ses_primary","location":{"directory":"/workspace/with space + λ"}}],"cursor":{"next":"next=+/literal"}}`)
		case "/reverse/proxy/api/session/ses_primary":
			_, _ = io.WriteString(w, `{"data":{"id":"ses_primary","location":{"directory":"/workspace/with space + λ"}}}`)
		case "/reverse/proxy/api/session/ses_primary/message":
			_, _ = io.WriteString(w, `{"data":[{"id":"msg_prior","type":"user","text":"Previously saved"}],"cursor":{}}`)
		case "/reverse/proxy/api/session/ses_primary/fork":
			_, _ = io.WriteString(w, `{"data":{"id":"ses_fork","parentID":"ses_primary","location":{"directory":"/workspace/with space + λ"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := New(server.URL+"/reverse/proxy/", Options{Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.Info(ctx)
	if err != nil || info.Version != "2.4.5" || info.Capabilities == nil || !info.Capabilities.PersistentPTY {
		t.Fatalf("Info = %+v, %v", info, err)
	}
	location, err := client.Location(ctx, directory)
	if err != nil || location.Directory != directory || location.Project.ID != "project_fixture" {
		t.Fatalf("Location = %+v, %v", location, err)
	}
	archive := false
	filter := SessionFilter{Directory: directory, RootOnly: true, Archived: &archive, Limit: 2}
	first, err := client.Sessions(ctx, filter)
	if err != nil || first.Cursor.Next != cursor || len(first.Data) != 1 {
		t.Fatalf("Sessions = %+v, %v", first, err)
	}
	filter.Cursor = first.Cursor.Next
	if _, err := client.Sessions(ctx, filter); err != nil {
		t.Fatal(err)
	}
	session, err := client.Session(ctx, sessionID)
	if err != nil || session.Location.Directory != directory {
		t.Fatalf("Session = %+v, %v", session, err)
	}
	for _, history := range []MessageFilter{{Limit: 2}, {Cursor: cursor, Type: "user"}} {
		page, err := client.Messages(ctx, sessionID, history)
		if err != nil || len(page.Data) != 1 || page.Data[0].Text != "Previously saved" {
			t.Fatalf("Messages = %+v, %v", page, err)
		}
	}
	fork, err := client.Fork(ctx, sessionID, messageID)
	if err != nil || fork.ID != "ses_fork" || fork.ParentID != sessionID {
		t.Fatalf("Fork = %+v, %v", fork, err)
	}

	close(requests)
	var got []seen
	for request := range requests {
		got = append(got, request)
	}
	want := []seen{
		{"GET", "/reverse/proxy/api/info", "", ""},
		{"GET", "/reverse/proxy/api/location", "location%5Bdirectory%5D=%2Fworkspace%2Fwith+space+%2B+%CE%BB", ""},
		{"GET", "/reverse/proxy/api/session", "archived=false&directory=%2Fworkspace%2Fwith+space+%2B+%CE%BB&limit=2&order=desc&parentID=null", ""},
		{"GET", "/reverse/proxy/api/session", "cursor=next%3D%2B%2Fliteral", ""},
		{"GET", "/reverse/proxy/api/session/ses_primary", "", ""},
		{"GET", "/reverse/proxy/api/session/ses_primary/message", "limit=2&order=desc", ""},
		{"GET", "/reverse/proxy/api/session/ses_primary/message", "cursor=next%3D%2B%2Fliteral&type=user", ""},
		{"POST", "/reverse/proxy/api/session/ses_primary/fork", "", `{"before":"msg_prior"}`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requests:\n got %+v\nwant %+v", got, want)
	}
}

func TestDiscoveryDistinguishesAuthAndIncompatibleEndpoints(t *testing.T) {
	cases := []struct {
		name   string
		mime   string
		status int
		body   string
	}{
		{"HTML", "text/html", 200, "<!doctype html>"},
		{"missing V2", "text/plain", 404, "not found"},
		{"not authorized", "application/json", 401, `{"_tag":"UnauthorizedError","message":"Authentication required"}`},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.mime)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer target.Close()
			client, err := New(target.URL, Options{})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Info(t.Context())
			if tt.status == 401 {
				var failure *HTTPError
				if !errors.As(err, &failure) || failure.StatusCode != 401 || failure.Kind != "UnauthorizedError" {
					t.Fatalf("auth error = %v", err)
				}
			} else if !errors.Is(err, ErrProtocol) {
				t.Fatalf("protocol error = %v", err)
			}
		})
	}
}

func TestRedirectDoesNotIssueRequestsToAnotherEndpoint(t *testing.T) {
	leaked := make(chan struct{}, 1)
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		leaked <- struct{}{}
	}))
	defer destination.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	client, err := New(redirect.URL, Options{Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Info(t.Context())
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("redirect error = %v", err)
	}
	select {
	case <-leaked:
		t.Fatal("the client followed a redirect to another endpoint")
	default:
	}
}

func TestNativeEventHandshakeAndCancellation(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/event" || req.Header.Get("Accept") != "text/event-stream" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": ready\n\nid: evt_connected\ndata: {\"id\":\"evt_connected\",\ndata: \"type\":\"server.connected\",\"data\":{\"stream\":\"stream_fixture\"}}\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		<-req.Context().Done()
	}))
	defer target.Close()

	client, err := New(target.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	event, err := stream.Recv()
	if err != nil || event.ID != "evt_connected" || event.Type != "server.connected" ||
		!strings.Contains(string(event.Data), "stream_fixture") {
		t.Fatalf("event = %+v, %v", event, err)
	}
	cancel()
	if _, err := stream.Recv(); err == nil {
		t.Fatal("the stream continued after cancellation")
	}
}

func TestNativeHistoryCanReadMaximumSizedFile(t *testing.T) {
	const maxV2FileSize = 20_000_000
	size := base64.StdEncoding.EncodedLen(maxV2FileSize)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"type":"user","id":"msg_file","files":[{"mime":"image/png","data":"`)
		_, _ = io.WriteString(w, strings.Repeat("A", size-1)+"=")
		_, _ = io.WriteString(w, `"}]}],"cursor":{}}`)
	}))
	defer server.Close()
	client, err := New(server.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.Messages(t.Context(), "ses_files", MessageFilter{Limit: 1})
	if err != nil || len(page.Data) != 1 || len(page.Data[0].Files) != 1 {
		t.Fatalf("max-sized native history file: %v", err)
	}
	if got := len(page.Data[0].Files[0].Data); got != size {
		t.Fatalf("attachment base64 length: got %d, want %d", got, size)
	}
}
