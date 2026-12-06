package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// Plan 08g: empty session composer is a tall chrome stack (pad + textarea +
// blank + mode line + hint), not a one-line strip + separate status bar.
func TestComposer_EmptySessionIsTall(t *testing.T) {
	m := New(Config{
		URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4",
		SessionID: "ses_1", Directory: "/Users/rotemmiz/git/opcode42_1",
	})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 40})
	view := stripANSI(m.composerView())
	if h := lipgloss.Height(m.composerView()); h < 4 {
		t.Fatalf("empty composer height = %d, want ≥ 4 (pad+input+gap+mode+hint)\n%s", h, view)
	}
	for _, want := range []string{"Build", "claude-sonnet-4", "anthropic", "ctrl+p", "commands", "/Users/rotemmiz/git/opcode42_1"} {
		if !strings.Contains(view, want) {
			t.Errorf("composer missing %q\n%s", want, view)
		}
	}
	if got, want := m.input.Width(), m.composerInnerWidth(); got != want {
		t.Errorf("textarea width = %d, want composerInnerWidth %d", got, want)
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

func TestComposerInnerWidth_AccountsForBorderAndPadding(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 40})
	// barWidth - 1 (border) - 4 (pad) = barWidth - 5
	if got, want := m.composerInnerWidth(), m.barWidth()-5; got != want {
		t.Fatalf("composerInnerWidth = %d, want %d", got, want)
	}
}

func TestResizeComposer_SplashHasNoStreamGutter(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	if m.screen != ScreenSplash {
		t.Fatalf("screen = %v, want splash", m.screen)
	}
	if m.streamWidth != 80 {
		t.Fatalf("splash streamWidth = %d, want full width 80 (no stream gutter)", m.streamWidth)
	}
	m.screen = ScreenSession
	m.cfg.SessionID = "ses_1"
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 40})
	want := m.leftColumnWidth() - 2*streamGutter
	if m.streamWidth != want {
		t.Fatalf("session streamWidth = %d, want guttered %d", m.streamWidth, want)
	}
}

func TestAcPopupY_DoesNotDoubleCountHint(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 40})
	m.input.SetValue("/")
	m, _ = m.refreshAutocomplete()
	composerH := lipgloss.Height(m.composerView())
	y := m.acPopupY()
	acH := lipgloss.Height(m.autocompleteView())
	// Popup bottom should sit exactly on top of the composer (no 1-row gap
	// from double-counting the hint).
	if want := m.height - composerH - acH; y != want && want >= 0 {
		t.Fatalf("acPopupY = %d, want %d (height=%d composerH=%d acH=%d)", y, want, m.height, composerH, acH)
	}
}
