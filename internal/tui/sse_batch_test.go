package tui

import (
	"encoding/json"
	"testing"

	opcode42client "github.com/rotemmiz/opcode42/sdk/go"
)

func TestCoalesceSSEEvents_ConcatenatesSamePartDeltas(t *testing.T) {
	mk := func(id, delta string) opcode42client.SSEEvent {
		raw, _ := json.Marshal(partDeltaProps{
			MessageID: "msg_1", PartID: "prt_1", Field: "text", Delta: delta,
		})
		return opcode42client.SSEEvent{ID: id, Type: "message.part.delta", Properties: raw}
	}
	other := opcode42client.SSEEvent{ID: "evt_x", Type: "message.updated", Properties: []byte(`{}`)}
	got := coalesceSSEEvents([]opcode42client.SSEEvent{
		mk("1", "Hel"),
		mk("2", "lo"),
		other,
		mk("3", " "),
		mk("4", "world"),
	})
	if len(got) != 3 {
		t.Fatalf("got %d events, want 3 (2 coalesced delta groups + message.updated): %+v", len(got), got)
	}
	if got[0].Type != "message.part.delta" || got[0].ID != "2" {
		t.Fatalf("first coalesced delta = %+v, want id=2", got[0])
	}
	var p partDeltaProps
	if !decode(got[0].Properties, &p) || p.Delta != "Hello" {
		t.Fatalf("first delta text = %q, want Hello", p.Delta)
	}
	if got[1].Type != "message.updated" {
		t.Fatalf("middle event = %s, want message.updated", got[1].Type)
	}
	if !decode(got[2].Properties, &p) || p.Delta != " world" {
		t.Fatalf("second delta text = %q, want \" world\"", p.Delta)
	}
}

func TestCoalesceSSEEvents_DoesNotMergeDifferentParts(t *testing.T) {
	a, _ := json.Marshal(partDeltaProps{MessageID: "m", PartID: "a", Field: "text", Delta: "1"})
	b, _ := json.Marshal(partDeltaProps{MessageID: "m", PartID: "b", Field: "text", Delta: "2"})
	got := coalesceSSEEvents([]opcode42client.SSEEvent{
		{Type: "message.part.delta", Properties: a},
		{Type: "message.part.delta", Properties: b},
	})
	if len(got) != 2 {
		t.Fatalf("got %d, want 2 separate deltas", len(got))
	}
}

func TestApplySSEBatch_CoalescedDeltasOneStoreUpdate(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen = ScreenSession
	m.width, m.height = 80, 24
	m.store = m.store.Reduce(ev("session.updated", map[string]any{
		"info": map[string]any{"id": "ses_1", "title": "t", "time": map[string]any{"created": 1}},
	}))
	m.store = m.store.Reduce(ev("message.updated", map[string]any{
		"info": map[string]any{"id": "msg_1", "sessionID": "ses_1", "role": "assistant", "time": map[string]any{"created": 1}},
	}))
	m.store = m.store.Reduce(ev("message.part.updated", map[string]any{
		"part": map[string]any{"id": "prt_1", "messageID": "msg_1", "sessionID": "ses_1", "type": "text", "text": ""},
	}))
	var batch []opcode42client.SSEEvent
	for _, d := range []string{"The", " quick", " brown", " fox"} {
		raw, _ := json.Marshal(partDeltaProps{MessageID: "msg_1", PartID: "prt_1", Field: "text", Delta: d})
		batch = append(batch, opcode42client.SSEEvent{Type: "message.part.delta", Properties: raw})
	}
	batch = coalesceSSEEvents(batch)
	if len(batch) != 1 {
		t.Fatalf("coalesce left %d events, want 1", len(batch))
	}
	before := m.eventCount
	m, cmd := m.applySSEBatch(batch)
	if cmd == nil {
		t.Fatal("applySSEBatch should re-issue listenCmd")
	}
	if m.eventCount != before+1 {
		t.Fatalf("eventCount delta = %d, want 1", m.eventCount-before)
	}
	if got := m.store.parts["msg_1"][0].Text; got != "The quick brown fox" {
		t.Fatalf("text = %q", got)
	}
}
