package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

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
