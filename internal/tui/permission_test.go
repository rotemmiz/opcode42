package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func askPermission(t *testing.T, m Model, action string, metadata map[string]any) Model {
	t.Helper()
	event := openv2.Event{Type: "permission.asked", Data: rawState(t, openv2.PermissionRequest{
		ID: "perm_1", SessionID: "ses_1", Action: action, Metadata: rawState(t, metadata),
	})}
	m, _ = m.nativePermissionFrame(event)
	return m
}

func TestPermission_AskedThenRepliedReduces(t *testing.T) {
	m := openSes(NewV2(Config{URL: "http://x"}), "ses_1")
	t.Cleanup(m.Close)
	m = askPermission(t, m, "bash", map[string]any{"command": "ls"})
	if len(m.store.permissions) != 1 || m.store.permissions[0].ID != "perm_1" {
		t.Fatalf("permission.asked should add a pending permission: %+v", m.store.permissions)
	}
	reply := openv2.Event{Type: "permission.replied", Data: []byte(`{"sessionID":"ses_1","requestID":"perm_1"}`)}
	m, _ = m.nativePermissionFrame(reply)
	if len(m.store.permissions) != 0 {
		t.Fatalf("permission.replied should clear it, got %+v", m.store.permissions)
	}
}

func TestPermission_OverlayBlocksAndReplies(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/session/ses_1/permission/perm_1/reply" {
			t.Errorf("unexpected permission reply: %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Decision openv2.PermissionDecision `json:"decision"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Decision != openv2.AllowOnce {
			t.Errorf("permission decision = %q, err = %v", body.Decision, err)
		}
		if attempts.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	m := openSes(NewV2(Config{URL: server.URL}), "ses_1")
	t.Cleanup(m.Close)
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = askPermission(t, m, "bash", map[string]any{"command": "ls"})

	if m.pendingPermission() == nil {
		t.Fatal("a pending permission should be present")
	}
	// the overlay renders the action + detail
	view := m.renderView()
	for _, want := range []string{"Permission required", "bash", "ls"} {
		if !strings.Contains(view, want) {
			t.Fatalf("permission overlay missing %q", want)
		}
	}
	// typing does NOT reach the composer while blocked
	m, _ = step(t, m, key("x"))
	if m.input.Value() != "" {
		t.Fatal("keys should not reach the composer while a permission is pending")
	}
	// enter dispatches a reply (the default selection is "once"); the overlay
	// STAYS up (no optimistic clear) until the reply resolves — a failed POST
	// must not silently drop a blocked request.
	m, cmd := step(t, m, key("enter"))
	if cmd == nil {
		t.Fatal("enter should dispatch a reply")
	}
	if m.pendingPermission() == nil || !m.permState.replying {
		t.Fatal("overlay should stay up (replying) until the reply resolves")
	}
	// failure keeps the request so the user can retry
	mFail, _ := step(t, m, cmd())
	if mFail.pendingPermission() == nil || mFail.permState.replying {
		t.Fatal("a failed reply should keep the request and clear the replying flag")
	}
	// success clears it
	mRetry, retry := step(t, mFail, key("enter"))
	if retry == nil {
		t.Fatal("enter should retry the failed reply")
	}
	mOK, _ := step(t, mRetry, retry())
	if mOK.pendingPermission() != nil {
		t.Fatal("a successful reply should clear the permission")
	}
}

// TestPermission_ShortcutKeys verifies the opencode-matching shortcuts
// (plan 17 §B2): tab/left/h/right/l shift selection, enter confirms, esc
// escapes. The old a/s/r shortcuts no longer work.
func TestPermission_ShortcutKeys(t *testing.T) {
	mk := func() Model {
		m := openSes(NewV2(Config{URL: "http://x"}), "ses_1")
		m = askPermission(t, m, "edit", nil)
		return m
	}
	// The legacy a/s/r shortcuts are NOT dispatch replies anymore (they're
	// not in opencode's keymap; plan 17 §B2).
	for _, kk := range []string{"a", "s", "r"} {
		m := mk()
		_, cmd := m.handlePermissionKey(key(kk))
		if cmd != nil {
			t.Fatalf("%q should NOT dispatch a reply (only tab/arrows + enter; plan 17 §B2)", kk)
		}
		if m.permState.stage != permStagePermission {
			t.Fatalf("%q should not transition the stage", kk)
		}
	}
	// enter dispatches a reply (default selection is "once").
	m := mk()
	next, cmd := m.handlePermissionKey(key("enter"))
	if cmd == nil {
		t.Fatal("enter should dispatch a reply (default selection = once)")
	}
	m = next.(Model)
	if !m.permState.replying {
		t.Fatal("enter should mark the state as replying")
	}

	// tab / right / l move the selection right without replying.
	for _, kk := range []string{"tab", "right", "l"} {
		mm := mk()
		nn, _ := mm.handlePermissionKey(key(kk))
		if got := nn.(Model).permState.selected; got != permOptAlways {
			t.Fatalf("%q should move selection to always (1), got %v", kk, got)
		}
	}

	// left / h move the selection left (wrapping) without replying.
	for _, kk := range []string{"left", "h"} {
		mm := mk()
		// move to index 1 first, then left back to 0
		nn, _ := mm.handlePermissionKey(key("right"))
		mm = nn.(Model)
		nn, _ = mm.handlePermissionKey(key(kk))
		if got := nn.(Model).permState.selected; got != permOptOnce {
			t.Fatalf("%q should move selection back to once (0), got %v", kk, got)
		}
	}

	// shift+tab moves the selection left (wrapping from 0 → last).
	m = mk()
	next, _ = m.handlePermissionKey(key("shift+tab"))
	if got := next.(Model).permState.selected; got != permOptReject {
		t.Fatalf("shift+tab should wrap selection to reject (2), got %v", got)
	}
}

// TestPermission_ThreeStageFlow verifies the 3-stage state machine
// (plan 17 §B3): permission → always confirm → reject message.
func TestPermission_ThreeStageFlow(t *testing.T) {
	m := openSes(NewV2(Config{URL: "http://x"}), "ses_1")
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = askPermission(t, m, "bash", map[string]any{"command": "ls"})

	// Stage 1: permission. Select "always" (tab) and confirm (enter) →
	// transition to the always stage.
	if m.permState.stage != permStagePermission {
		t.Fatalf("initial stage should be permission, got %v", m.permState.stage)
	}
	m, _ = step(t, m, key("tab")) // once → always
	if m.permState.selected != permOptAlways {
		t.Fatalf("tab should move selection to always, got %v", m.permState.selected)
	}
	m, _ = step(t, m, key("enter"))
	if m.permState.stage != permStageAlways {
		t.Fatalf("confirming always should transition to the always stage, got %v", m.permState.stage)
	}
	if m.permState.selected != permOptConfirm {
		t.Fatalf("always stage's default selection should be confirm, got %v", m.permState.selected)
	}

	// Stage 2: always. Cancel returns to the permission stage.
	m, _ = step(t, m, key("tab")) // confirm → cancel
	if m.permState.selected != permOptCancel {
		t.Fatalf("tab should move selection to cancel, got %v", m.permState.selected)
	}
	m, _ = step(t, m, key("enter"))
	if m.permState.stage != permStagePermission {
		t.Fatalf("cancel should return to the permission stage, got %v", m.permState.stage)
	}

	// Stage 1 again: select "reject" and confirm → transition to the
	// reject stage. After the cancel we're at permOptAlways (index 1);
	// one tab moves to permOptReject (index 2).
	m, _ = step(t, m, key("tab")) // always → reject
	if m.permState.selected != permOptReject {
		t.Fatalf("one tab should move selection to reject, got %v", m.permState.selected)
	}
	m, _ = step(t, m, key("enter"))
	if m.permState.stage != permStageReject {
		t.Fatalf("confirming reject should transition to the reject stage, got %v", m.permState.stage)
	}

	// Stage 3: reject. Type a message, then enter dispatches the reject
	// reply with the message attached.
	m, _ = step(t, m, key("n"))
	m, _ = step(t, m, key("o"))
	if m.permState.message != "no" {
		t.Fatalf("typing should append to the reject message, got %q", m.permState.message)
	}
	m, cmd := step(t, m, key("enter"))
	if cmd == nil {
		t.Fatal("enter in the reject stage should dispatch the reject reply")
	}
	if !m.permState.replying {
		t.Fatal("reject send should mark the state as replying")
	}
}

// TestPermission_EscapeTransitions verifies the esc key behavior
// (permissionEscape, permission.shared.ts:242-256):
//   - from the always stage → back to the permission stage
//   - from the permission stage → transition to the reject stage
//   - from the reject stage → back to the permission stage (cancel)
func TestPermission_EscapeTransitions(t *testing.T) {
	m := openSes(NewV2(Config{URL: "http://x"}), "ses_1")
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = askPermission(t, m, "edit", nil)

	// permission → reject (esc)
	m, _ = step(t, m, key("esc"))
	if m.permState.stage != permStageReject {
		t.Fatalf("esc from permission should go to reject, got %v", m.permState.stage)
	}
	// reject → permission (esc = cancel). permCancelReject keeps
	// selected = permOptReject (matching opencode's permissionCancel,
	// permission.shared.ts:234-240).
	m, _ = step(t, m, key("esc"))
	if m.permState.stage != permStagePermission {
		t.Fatalf("esc from reject should cancel back to permission, got %v", m.permState.stage)
	}
	if m.permState.selected != permOptReject {
		t.Fatalf("cancel from reject should keep selected at reject, got %v", m.permState.selected)
	}
	// permission → always: tab wraps reject→once, tab once→always, enter.
	m, _ = step(t, m, key("tab")) // reject → once (wrap)
	m, _ = step(t, m, key("tab")) // once → always
	m, _ = step(t, m, key("enter"))
	if m.permState.stage != permStageAlways {
		t.Fatal("expected always stage")
	}
	// always → permission (esc)
	m, _ = step(t, m, key("esc"))
	if m.permState.stage != permStagePermission {
		t.Fatalf("esc from always should return to permission, got %v", m.permState.stage)
	}
}
