package tui

import (
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

// The parent view includes decisions from direct children in arrival order.
// A child view surfaces only decisions for that child.
func TestPendingScope_ParentAggregatesChildren(t *testing.T) {
	m := openSes(NewV2(Config{URL: "http://x"}), "ses_parent")
	m.store.sessions = append(m.store.sessions,
		Session{ID: "ses_child1", ParentID: "ses_parent"},
		Session{ID: "ses_child2", ParentID: "ses_parent"})

	m.store.permissions = []Permission{
		{ID: "p_unrelated", SessionID: "ses_other", Permission: "bash"},
		{ID: "p_child", SessionID: "ses_child1", Permission: "edit"},
		{ID: "p_parent", SessionID: "ses_parent", Permission: "bash"},
	}
	m.nativeForms = []openv2.Form{
		{ID: "form_unrelated", SessionID: "ses_other"},
		{ID: "form_child", SessionID: "ses_child2"},
		{ID: "form_parent", SessionID: "ses_parent"},
	}

	// Parent view: oldest in-scope permission is the child's (FIFO among
	// scoped entries — p_unrelated is skipped).
	if got := m.pendingPermission(); got == nil || got.ID != "p_child" {
		t.Fatalf("parent pendingPermission = %+v, want p_child", got)
	}
	if got := m.pendingNativeForm(); got == nil || got.ID != "form_child" {
		t.Fatalf("parent pending form = %+v, want form_child", got)
	}

	m.cfg.SessionID = "ses_child1"
	if got := m.pendingPermission(); got == nil || got.ID != "p_child" {
		t.Fatalf("child pending permission = %+v, want p_child", got)
	}
	if got := m.pendingNativeForm(); got != nil {
		t.Fatalf("first child pending form = %+v, want nil", got)
	}
	m.cfg.SessionID = "ses_child2"
	if got := m.pendingNativeForm(); got == nil || got.ID != "form_child" {
		t.Fatalf("second child pending form = %+v, want form_child", got)
	}

	// Splash / no open session / not on session screen: nothing pending.
	m.cfg.SessionID = ""
	if got := m.pendingPermission(); got != nil {
		t.Fatalf("splash pendingPermission = %+v, want nil", got)
	}
	m.cfg.SessionID = "ses_parent"
	m.screen = ScreenSplash
	if got := m.pendingPermission(); got != nil {
		t.Fatalf("ScreenSplash pendingPermission = %+v, want nil", got)
	}
}

// TestPendingScope_RootWithoutChildrenStillSeesOwn verifies a lone root
// session still surfaces its own pending prompts (scope = {self}).
func TestPendingScope_RootWithoutChildrenStillSeesOwn(t *testing.T) {
	m := openSes(New(Config{URL: "http://x"}), "ses_1")
	m.store.permissions = []Permission{
		{ID: "p_other", SessionID: "ses_x", Permission: "bash"},
		{ID: "p_own", SessionID: "ses_1", Permission: "edit"},
	}
	if got := m.pendingPermission(); got == nil || got.ID != "p_own" {
		t.Fatalf("root pendingPermission = %+v, want p_own", got)
	}
}

// TestPendingScopeIDs_FlatOneLevel verifies grandchildren are NOT in scope
// (opencode aggregates one level only).
func TestPendingScopeIDs_FlatOneLevel(t *testing.T) {
	m := openSes(New(Config{URL: "http://x"}), "ses_parent")
	m.store.sessions = []Session{
		{ID: "ses_parent"},
		{ID: "ses_child", ParentID: "ses_parent"},
		{ID: "ses_grand", ParentID: "ses_child"},
	}
	scope := m.pendingScopeIDs()
	if !scope["ses_parent"] || !scope["ses_child"] {
		t.Fatalf("scope = %v, want parent+child", scope)
	}
	if scope["ses_grand"] {
		t.Fatalf("scope must not include grandchild: %v", scope)
	}
}

// TestPendingScopeIDs_UnloadedSessionIsEmpty verifies we do not guess
// parent-vs-child when the open session is not yet in store.sessions.
func TestPendingScopeIDs_UnloadedSessionIsEmpty(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_maybe_child"})
	m.screen = ScreenSession
	if scope := m.pendingScopeIDs(); scope != nil {
		t.Fatalf("unloaded session scope = %v, want nil", scope)
	}
}
