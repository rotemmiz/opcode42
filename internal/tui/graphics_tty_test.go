package tui

import (
	"strings"
	"testing"
)

// Stream/compose must never embed iTerm OSC payloads (cursedRenderer turns
// them into visible base64).
func TestComposeView_NoImageOSC(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.width, m.height = 80, 24
	m.screen = ScreenSession
	m.cfg.SessionID = "ses_1"
	m.view.images = true
	m.pendingFiles = []pendingFile{{
		Filename: "clip",
		Mime:     "image/png",
		URL:      "data:image/png;base64,iVBORw0KGgo=",
	}}
	out := m.composeView()
	if strings.Contains(out, "\x1b]1337") || strings.Contains(out, "iVBORw0KGgo") {
		t.Fatal("composeView must not embed image OSC/base64 (shows as garbage in terminal)")
	}
}
