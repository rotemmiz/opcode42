package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestGraphicsAfterFrame_AppendedToComposeView(t *testing.T) {
	withEnv(t, map[string]string{"TERM_PROGRAM": "iTerm.app", "TERM": "xterm-256color"})
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m = m.autoEnableImagesIfCapable()
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.screen = ScreenSession
	m.view.images = true
	m.pendingFiles = []pendingFile{{
		Filename: "clipboard",
		Mime:     "image/png",
		URL:      tinyPNGDataURL(),
	}}
	out := m.composeView()
	if !strings.Contains(out, "\x1b]1337") {
		t.Fatalf("composeView must append iTerm OSC after canvas; len=%d", len(out))
	}
}
