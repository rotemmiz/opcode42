package tui

import (
	"encoding/json"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestH16_ToastShow(t *testing.T) {
	m := New(Config{URL: "http://x"})
	props, _ := json.Marshal(map[string]any{"message": "hello from server", "variant": "success"})
	nm, cmd, ok := m.handleTUIControlEvent("tui.toast.show", props)
	if !ok {
		t.Fatal("should handle tui.toast.show")
	}
	if len(nm.toasts) != 1 || nm.toasts[0].kind != toastSuccess {
		t.Fatalf("toasts = %+v", nm.toasts)
	}
	if cmd == nil {
		t.Fatal("toast should kick anim")
	}
}

func TestH16_PromptAppend(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.input.SetValue("hi")
	props, _ := json.Marshal(map[string]any{"text": " there"})
	nm, _, ok := m.handleTUIControlEvent("tui.prompt.append", props)
	if !ok {
		t.Fatal("should handle tui.prompt.append")
	}
	if nm.input.Value() != "hi there" {
		t.Fatalf("composer = %q", nm.input.Value())
	}
}

func TestH16_SessionSelect(t *testing.T) {
	m := NewV2(Config{URL: "http://x", SessionID: "ses_old"})
	props, _ := json.Marshal(map[string]any{"sessionID": "ses_new"})
	nm, cmd, ok := m.handleTUIControlEvent("tui.session.select", props)
	if !ok {
		t.Fatal("should handle tui.session.select")
	}
	if nm.cfg.SessionID != "ses_new" {
		t.Fatalf("SessionID = %q", nm.cfg.SessionID)
	}
	if cmd == nil {
		t.Fatal("should load messages for new session")
	}
}

func TestH16_CommandExecute_PromptClear(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.input.SetValue("draft")
	m.pendingFiles = []pendingFile{{}}
	m.pasteParts = []pastePart{{}}
	m.nativeMentions = []nativeMention{{}}
	props, _ := json.Marshal(map[string]any{"command": "prompt.clear"})
	nm, _, ok := m.handleTUIControlEvent("tui.command.execute", props)
	if !ok {
		t.Fatal("should handle tui.command.execute")
	}
	if nm.input.Value() != "" || len(nm.pendingFiles) != 0 || len(nm.pasteParts) != 0 || len(nm.nativeMentions) != 0 {
		t.Fatal("prompt.clear must remove the full draft and its staged inputs")
	}
}

func TestNativeTUIControlRoutesBeforeSessionFiltering(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Directory: "/work", SessionID: "ses_1"})
	defer m.Close()
	frame := nativeFrameMsg{frame: openv2.Event{Type: "tui.prompt.append", Data: json.RawMessage(`{"text":"draft"}`)}}
	frame.frame.Location = &openv2.LocationReference{Directory: "/other"}
	m, cmd := step(t, m, frame)
	if m.input.Value() != "" || cmd == nil {
		t.Fatal("a foreign workspace event must be ignored and the event stream must continue")
	}
	frame.frame.Location.Directory = m.cfg.Directory
	frame.frame.Location.WorkspaceID = "wrk_other"
	m, _ = step(t, m, frame)
	if m.input.Value() != "" {
		t.Fatal("an event for another workspace must stay isolated when directories match")
	}
	frame.frame.Location.WorkspaceID = ""
	m, _ = step(t, m, frame)
	if m.input.Value() != "draft" {
		t.Fatalf("a workspace control event must update the composer, got %q", m.input.Value())
	}
	frame.frame = openv2.Event{Type: "tui.session.select", Data: json.RawMessage(`{"sessionID":"ses_2"}`)}
	m, _ = step(t, m, frame)
	if m.cfg.SessionID != "ses_2" {
		t.Fatalf("a global control event must select the requested session, got %q", m.cfg.SessionID)
	}
	m.nativeHistoryCursor = "older-page"
	frame.frame = openv2.Event{Type: "tui.command.execute", Data: json.RawMessage(`{"command":"session.first"}`)}
	m, _ = step(t, m, frame)
	if m.nativeHistoryCursor != "" || !m.scroll.PinnedToTop() {
		t.Fatal("session.first must anchor the oldest message and consume the history cursor")
	}
}
