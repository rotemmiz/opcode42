package tui

import (
	"encoding/json"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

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
