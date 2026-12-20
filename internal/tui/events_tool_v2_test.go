package tui

import (
	"encoding/json"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestNativeToolReconcilesLiveAndDurableStateByCallID(t *testing.T) {
	const session, message, call = "ses_tool", "msg_assistant", "call_shell"
	mirror := newStore()
	apply := func(kind, fields string) {
		t.Helper()
		data := json.RawMessage(`{"sessionID":"` + session + `","assistantMessageID":"` + message + `",` + fields + `}`)
		mirror = mirror.reduceNativeTranscript(session, openv2.Event{Type: kind, Created: 1000, Data: data})
	}
	apply("session.step.started", `"started":1000`)
	apply("session.tool.input.started", `"id":"`+call+`","name":"shell"`)
	apply("session.tool.called", `"id":"`+call+`","input":{"command":"printf fixture"}`)
	apply("session.tool.progress", `"id":"`+call+`","metadata":{"output":"visible while running"}`)
	live := mirror.parts[message]
	if len(live) != 1 || live[0].Tool != "shell" || live[0].CallID != call {
		t.Fatalf("wrong native tool identity: %+v", live)
	}
	state, _ := parseToolState(live[0].State)
	if state.Status != "running" || state.Output != "visible while running" {
		t.Fatalf("live output did not render: %+v", state)
	}
	apply("session.tool.success", `"id":"`+call+`","content":[{"type":"text","text":"durable result"}]`)
	canonical := nativeContentID(message, 3)
	durable := Part{ID: canonical, MessageID: message, SessionID: session, Type: "tool", Tool: "shell", CallID: call,
		State: json.RawMessage(`{"status":"running","input":{"command":"printf fixture"}}`)}
	item := wireWithParts{Info: mirror.messages[session][0], Parts: []Part{durable}}
	mirror = mirror.ingestNativePage(session, []wireWithParts{item}, false)
	apply("session.tool.progress", `"id":"`+call+`","metadata":{"output":"stale"}`)
	parts := mirror.parts[message]
	if len(parts) != 1 || parts[0].ID != canonical {
		t.Fatalf("live and durable output did not reconcile: %+v", parts)
	}
	state, _ = parseToolState(parts[0].State)
	if state.Status != "completed" || state.Output != "durable result" {
		t.Fatalf("stale events overwrote the completed result: %+v", state)
	}
}
