package tui

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

// H2 tests — ctrl+v clipboard paste + usage chip (plan 08f G.2 / G.4).

func TestH2_CtrlV_DispatchesReadClipboard(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	_, cmd := step(t, m, key("ctrl+v"))
	if cmd == nil {
		t.Fatal("ctrl+v should return readClipboardCmd")
	}
	msg := cmd()
	if _, ok := msg.(clipboardReadMsg); !ok {
		t.Fatalf("ctrl+v cmd should yield clipboardReadMsg, got %T", msg)
	}
}

func TestH2_ClipboardRead_InsertsText(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m, _ = step(t, m, clipboardReadMsg{Mime: "text/plain", Data: []byte("from clip")})
	if got := m.input.Value(); got != "from clip" {
		t.Fatalf("text clipboard paste = %q, want %q", got, "from clip")
	}
}

func TestH2_ClipboardRead_ImageStagesPendingFile(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	png := []byte{0x89, 0x50, 0x4e, 0x47} // not a real PNG; staging only checks mime
	m, _ = step(t, m, clipboardReadMsg{Mime: "image/png", Data: png})
	if len(m.pendingFiles) != 1 {
		t.Fatalf("pendingFiles = %d, want 1", len(m.pendingFiles))
	}
	if !strings.HasPrefix(m.pendingFiles[0].URL, "data:image/png;base64,") {
		t.Fatalf("pending file URL = %q, want data URL", m.pendingFiles[0].URL)
	}
	if !strings.Contains(m.input.Value(), "[Image 1]") {
		t.Fatalf("composer should show [Image 1] marker, got %q", m.input.Value())
	}
	view := m.composerView()
	if !strings.Contains(view, "Image 1") {
		t.Fatalf("composerView should chip Image 1, got %q", view)
	}
}

// TestH2_EmptyPaste_DispatchesClipboardRead pins Cmd+V-with-image: bracketed
// paste arrives empty, so we read the system clipboard (image-first).
func TestH2_EmptyPaste_DispatchesClipboardRead(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	_, cmd := step(t, m, tea.PasteMsg{Content: ""})
	if cmd == nil {
		t.Fatal("empty PasteMsg should dispatch readClipboardCmd")
	}
}

func TestH2_UsageChip_LastAssistantTokens(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4", SessionID: "ses_1"})
	m.screen = ScreenSession
	m.choices = []modelChoice{{Provider: "anthropic", Model: "claude-sonnet-4", ContextLimit: 200000}}
	m.store.sessions = []Session{{ID: "ses_1", Cost: 0.0123}}
	m.store.messages["ses_1"] = []Message{
		{ID: "u1", Role: "user"},
		{ID: "a1", Role: "assistant", Tokens: MessageTokens{Input: 1000, Output: 500}},
	}
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	chip := m.usageChip()
	if chip == "" {
		t.Fatal("usageChip empty")
	}
	if !strings.Contains(chip, "1.5K") {
		t.Fatalf("usageChip should include token count, got %q", chip)
	}
	if !strings.Contains(chip, "%") {
		t.Fatalf("usageChip should include context %%, got %q", chip)
	}
	if !strings.Contains(chip, "$0.0123") {
		t.Fatalf("usageChip should include cost, got %q", chip)
	}
	bar := m.composerView()
	if !strings.Contains(bar, "1.5K") {
		t.Fatalf("composer hint row should show usage chip, got %q", bar)
	}
}

func TestH2_CtrlC_ClearsPendingFiles(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.pendingFiles = []pendingFile{{Filename: "clipboard", Mime: "image/png", URL: "data:image/png;base64,xx"}}
	m, _ = step(t, m, key("ctrl+c"))
	if len(m.pendingFiles) != 0 {
		t.Fatalf("ctrl+c should clear pendingFiles, got %d", len(m.pendingFiles))
	}
}

func TestH2_Submit_CreateSessionCarriesPendingFiles(t *testing.T) {
	const endpoint = "http://fixture"
	const prompt = "look at this"
	const fileURI = "data:image/png;base64,abcd"
	var sessionID string
	transport := commandFixtureTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/api/session":
			var create openv2.SessionCreate
			if err := json.NewDecoder(r.Body).Decode(&create); err != nil || create.ID == "" {
				t.Errorf("new session payload = %+v, %v", create, err)
			}
			sessionID = create.ID
			_ = json.NewEncoder(w).Encode(map[string]any{"data": openv2.Session{ID: sessionID}})
		case "/api/session/" + sessionID + "/prompt":
			var request openv2.Prompt
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.ID == "" || request.Text != prompt ||
				len(request.Files) != 1 || request.Files[0].URI != fileURI || request.Files[0].Name != "clipboard" {
				t.Errorf("prompt payload = %+v, %v", request, err)
			}
			item := openv2.InboxItem{ID: request.ID, SessionID: sessionID, Type: "user", Payload: openv2.InboxPayload{Text: prompt}}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": item})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	client, err := openv2.New(endpoint, openv2.Options{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	m := NewV2(Config{URL: endpoint})
	defer m.Close()
	m.native, m.conn = client, Connected
	m.input.SetValue(prompt)
	m.pendingFiles = []pendingFile{{Filename: "clipboard", Mime: "image/png", URL: fileURI}}

	next, cmd := m.submit()
	m = next.(Model)
	if cmd == nil || m.cfg.SessionID != "" || len(m.pendingFiles) != 1 {
		t.Fatal("the draft and file should remain on the home screen until admission")
	}
	result := cmd().(nativePromptMsg)
	if result.err != nil {
		t.Fatal(result.err)
	}
	m, _ = step(t, m, result)
	if sessionID == "" || m.cfg.SessionID != sessionID || m.screen != ScreenSession {
		t.Fatalf("admission should open the new session: got %q, want %q", m.cfg.SessionID, sessionID)
	}
	if len(m.pendingFiles) != 0 || m.input.Value() != "" {
		t.Fatal("admission should clear the submitted draft and attachment")
	}
}
