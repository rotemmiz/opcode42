package v2

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNativeInboxAllowsOpaqueCompaction(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"msg_control","sessionID":"ses_fixture","type":"compaction","payload":[false,3]},`+
			`{"id":"msg_user","sessionID":"ses_fixture","type":"user","payload":{"text":"queued text"}}]}`)
	}))
	defer target.Close()
	client, err := New(target.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	items, err := client.Inbox(t.Context(), "ses_fixture")
	if err != nil || len(items) != 2 || items[1].Payload.Text != "queued text" {
		t.Fatalf("inbox = %+v, %v", items, err)
	}
	body, err := json.Marshal(items[0].Payload)
	if err != nil || string(body) != `[false,3]` {
		t.Fatalf("compaction payload = %s, %v", body, err)
	}
}

func TestNativeEventAllowsNormalizedAttachment(t *testing.T) {
	const dataSize = 3 << 20
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"evt_attach","type":"session.inbox.enqueued","data":{"sessionID":"ses_fixture","inboxID":"msg_fixture","item":{"id":"msg_fixture","sessionID":"ses_fixture","type":"user","delivery":"queue","payload":{"text":"attachment","files":[{"mime":"image/png","data":"`)
		_, _ = io.WriteString(w, strings.Repeat("YWFh", dataSize/4))
		_, _ = io.WriteString(w, `"}]}}}}`+"\n\ndata: {\"id\":\"evt_next\",\"type\":\"server.connected\",\"data\":{}}\n\n")
	}))
	defer target.Close()
	client, err := New(target.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := client.Events(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	event, err := stream.Recv()
	if err != nil || event.Type != "session.inbox.enqueued" || len(event.Data) < dataSize {
		t.Fatalf("attachment event = %q, %d bytes, %v", event.Type, len(event.Data), err)
	}
	next, err := stream.Recv()
	if err != nil || next.ID != "evt_next" {
		t.Fatalf("next event = %+v, %v", next, err)
	}
}

func TestNativePromptAdmissionAllowsLargeResponseAndDottedIDs(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/api/session/ses_fixture.v2/prompt" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"id":"msg_fixture.v2","sessionID":"ses_fixture.v2","type":"user","payload":{"text":"pasted image","files":[{"data":"`)
		_, _ = io.WriteString(w, strings.Repeat("YWFh", (18<<20)/4))
		_, _ = io.WriteString(w, `"}]}}}`)
	}))
	defer target.Close()
	client, err := New(target.URL, Options{})
	if err != nil {
		t.Fatal(err)
	}
	item, err := client.AdmitPrompt(t.Context(), "ses_fixture.v2", Prompt{ID: "msg_fixture.v2", Text: "pasted image"})
	if err != nil || item.ID != "msg_fixture.v2" || item.Payload.Text != "pasted image" {
		t.Fatalf("admission = %+v, %v", item, err)
	}
	for _, invalid := range []string{".", "..", "../session", "ses_%2Fetc"} {
		if err := validateID(invalid); err == nil {
			t.Errorf("accepted unsafe route segment %q", invalid)
		}
	}
}
