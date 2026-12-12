package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestH14_MostRecentParentSession(t *testing.T) {
	sessions := []Session{
		{ID: "child", ParentID: "parent"},
		{ID: "parent", ParentID: ""},
		{ID: "older", ParentID: ""},
	}
	if got := mostRecentParentSessionID(sessions); got != "parent" {
		t.Fatalf("mostRecentParent = %q, want parent (first non-child)", got)
	}
	if got := mostRecentParentSessionID(nil); got != "" {
		t.Fatalf("empty list = %q", got)
	}
}

func TestH14_Continue_SelectsParent(t *testing.T) {
	m := New(Config{URL: "http://x", Continue: true, Provider: "p", Model: "m"})
	m, _ = step(t, m, sessionsLoadedMsg{sessions: []Session{
		{ID: "child", ParentID: "parent"},
		{ID: "parent"},
	}})
	if m.cfg.SessionID != "parent" {
		t.Fatalf("SessionID = %q, want parent", m.cfg.SessionID)
	}
	if m.screen != ScreenSession {
		t.Fatalf("screen = %v, want Session", m.screen)
	}
	if !m.startupSessionReady {
		t.Fatal("startupSessionReady should be set after continue resolves")
	}
}

func TestH14_Fork_DispatchesForkCmd(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Fork: true, Provider: "p", Model: "m"})
	nm, cmd := step(t, m, sessionsLoadedMsg{sessions: []Session{{ID: "ses_1"}}})
	if cmd == nil {
		t.Fatal("fork startup should dispatch forkSessionCmd")
	}
	if !nm.startupForkDone {
		t.Fatal("startupForkDone should be set after first fork dispatch")
	}
	if nm.startupSessionReady {
		t.Fatal("session should not be ready until forkedMsg")
	}
}

func TestH14_Prompt_PrefillsComposer(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Prompt: "hello world", Provider: "p", Model: "m"})
	if m.input.Value() != "hello world" {
		t.Fatalf("composer = %q", m.input.Value())
	}
	if !m.startupPromptArmed {
		t.Fatal("startupPromptArmed should be set")
	}
}

func TestH14_Agent_SetsOnNew(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Agent: "plan"})
	if m.agent != "plan" {
		t.Fatalf("agent = %q, want plan", m.agent)
	}
}

func TestH14_ApplyStartup_ContinueAndFork(t *testing.T) {
	m := New(Config{URL: "http://x", Continue: true, Fork: true})
	m, cmd := m.applyStartupSessionArgs([]Session{
		{ID: "child", ParentID: "p"},
		{ID: "p"},
	})
	if m.cfg.SessionID != "p" {
		t.Fatalf("SessionID = %q, want p", m.cfg.SessionID)
	}
	if cmd == nil || !m.startupForkDone {
		t.Fatal("expected fork cmd + forkDone")
	}
	if m.startupSessionReady {
		t.Fatal("session should not be ready until forkedMsg")
	}
}

func TestNativeAutoPermissionsReplyToTheRequestOwner(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Decision string }
		if r.Method != http.MethodPost || r.URL.Path != "/api/session/ses_1/permission/per_a/reply" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body.Decision != "once" {
			t.Errorf("unexpected auto-permission reply %s %s %+v", r.Method, r.URL.Path, body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	m := openSes(NewV2(Config{URL: server.URL, AutoPermissions: true}), "ses_1")
	defer m.Close()
	m, cmd := m.nativePermissionFrame(openv2.Event{Type: "permission.asked",
		Data: json.RawMessage(`{"id":"per_a","sessionID":"ses_1","action":"edit","resources":["*"]}`)})
	if cmd == nil {
		t.Fatal("auto permissions must reply to an owned request")
	}
	m, _ = step(t, m, cmd())
	if m.pendingPermission() != nil {
		t.Fatal("the completed reply must clear the pending request")
	}
}
