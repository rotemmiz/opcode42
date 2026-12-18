package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestNativeInboxShortcutReadsCurrentSession(t *testing.T) {
	const session = "ses_inbox"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/session/"+session+"/inbox" {
			t.Errorf("unexpected inbox request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"id":"msg_pending","sessionID":"ses_inbox","type":"user","delivery":"queue","payload":{"text":"Current prompt"}},
			{"id":"msg_other","sessionID":"ses_other","type":"user","delivery":"queue","payload":{"text":"Other prompt"}}
		]}`))
	}))
	defer server.Close()
	m := openSes(NewV2(Config{URL: server.URL}), session)
	t.Cleanup(m.Close)
	m, _ = step(t, m, tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl})
	m, cmd := step(t, m, key("t"))
	if m.modal != modalNativeInbox || cmd == nil {
		t.Fatal("ctrl+x t should open and fetch the session inbox")
	}
	m, _ = step(t, m, cmd())
	title, rows, _ := m.nativeInboxItems()
	if title != "Session inbox" || !slices.Equal(rows, []string{"queue · Current prompt"}) || m.nativeInbox.err != nil {
		t.Fatalf("session inbox = %q %v, err = %v", title, rows, m.nativeInbox.err)
	}
	m, _ = step(t, m, key("esc"))
	if m.modal != modalNone {
		t.Fatal("esc should close the session inbox")
	}
}

func TestNativeInboxRefreshesWhenDeliveryArrivesDuringRead(t *testing.T) {
	const session = "ses_inbox"
	model := NewV2(Config{URL: "http://127.0.0.1", SessionID: session})
	t.Cleanup(model.Close)
	model.nativeStream = &openv2.EventStream{}
	model, _ = model.openNativeInbox()
	old := nativeInboxMsg{
		client: model.native, session: session, generation: model.nativeInbox.generation,
		items: []openv2.InboxItem{{ID: "msg_pending", SessionID: session, Delivery: openv2.Steer}},
	}
	next, _ := model.nativeFrameResult(nativeFrameMsg{stream: model.nativeStream, frame: openv2.Event{
		Type: "session.inbox.delivered",
		Data: json.RawMessage(`{"sessionID":"ses_inbox","inboxID":"msg_pending"}`),
	}})
	model = next.(Model)
	next, reload := model.nativeInboxResult(old)
	model = next.(Model)
	if reload == nil || !model.nativeInbox.loading || model.nativeInbox.generation <= old.generation {
		t.Fatal("the inbox did not request a new snapshot after a racing delivery event")
	}
	next, _ = model.nativeInboxResult(nativeInboxMsg{
		client: model.native, session: session, generation: model.nativeInbox.generation,
	})
	_, rows, _ := next.(Model).nativeInboxItems()
	if len(rows) != 1 || rows[0] != "No queued requests" {
		t.Fatalf("new snapshot did not clear the delivered prompt: %v", rows)
	}
}
