package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// TestComposeView_NoBase64Garbage pins the regression: View must never
// embed iTerm OSC payloads (cursedRenderer turns them into visible base64).
func TestComposeView_NoBase64Garbage(t *testing.T) {
	withEnv(t, map[string]string{"TERM_PROGRAM": "iTerm.app", "TERM": "xterm-256color"})
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.screen = ScreenSession
	m.view.images = true
	m.pendingFiles = []pendingFile{{
		Filename: "clipboard",
		Mime:     "image/png",
		URL:      tinyPNGDataURL(),
	}}
	out := m.composeView()
	if strings.Contains(out, "\x1b]1337") || strings.Contains(out, "iVBORw0KGgo") {
		t.Fatal("composeView must not embed image OSC/base64 (shows as garbage in terminal)")
	}
}

func TestOpenImageExternallyCmd_WritesFile(t *testing.T) {
	// Don't actually open Preview in CI — just ensure the cmd returns a msg.
	// Start() may fail in headless; we only require a typed msg.
	msg := openImageExternallyCmd("image/png", []byte{0x89, 0x50, 0x4e, 0x47})()
	if _, ok := msg.(imagePreviewedMsg); !ok {
		t.Fatalf("got %T", msg)
	}
}
