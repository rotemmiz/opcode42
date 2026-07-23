package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// Plan 08g: empty session composer is a tall chrome stack (pad + textarea +
// mode line + hint), not a one-line strip + separate status bar.
func TestComposer_EmptySessionIsTall(t *testing.T) {
	m := New(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 40})
	view := stripANSI(m.composerView())
	if h := lipgloss.Height(m.composerView()); h < 3 {
		t.Fatalf("empty composer height = %d, want ≥ 3 (pad+input+mode+hint)\n%s", h, view)
	}
	for _, want := range []string{"Build", "claude-sonnet-4", "anthropic", "ctrl+p", "commands"} {
		if !strings.Contains(view, want) {
			t.Errorf("composer missing %q\n%s", want, view)
		}
	}
	// No separate status strip under the composer in buildFooter.
	footer := stripANSI(m.buildFooter(m.leftColumnWidth()))
	if strings.Count(footer, "Build") > 1 {
		t.Errorf("mode label should not be duplicated in footer\n%s", footer)
	}
}

func TestComposerRowCap_MatchesOpencodeDefault(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.height = 60
	if got, want := m.composerRowCap(), 20; got != want {
		t.Fatalf("height=60 cap = %d, want max(6, 60/3)=%d", got, want)
	}
	m.height = 12
	if got, want := m.composerRowCap(), 6; got != want {
		t.Fatalf("height=12 cap = %d, want floor %d", got, want)
	}
	m.composerMaxRows = 10
	if got := m.composerRowCap(); got != 10 {
		t.Fatalf("prompt.max_height override = %d, want 10", got)
	}
}
