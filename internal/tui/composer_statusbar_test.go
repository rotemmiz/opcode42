package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// TestComposer_HasBgElevBackground asserts plan 17 §F1: the composer paints an
// elevated surface (BgElev, Opcode42's solid equivalent of opencode's
// semi-opaque "surface" token, theme.ts:512). lipgloss emits no ANSI escapes in
// the no-TTY test environment, so the bg token is asserted via the
// composerBackground() helper rather than by scanning the render output.
func TestComposer_HasBgElevBackground(t *testing.T) {
	for _, tn := range []string{"opcode42-dark", "opcode42-light", "monochrome"} {
		t.Run(tn, func(t *testing.T) {
			m := NewV2(Config{URL: "http://x"})
			m = m.applyThemeByName(tn)
			m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
			if got, want := m.composerBackground(), m.styles.P.BgElev; got != want {
				t.Fatalf("theme %s: composerBackground = %q, want BgElev %q", tn, got, want)
			}
			if m.styles.P.BgElev == "" {
				t.Fatalf("theme %s: BgElev token is empty", tn)
			}
		})
	}
}

// TestStatusBar_OwnBackgroundDistinctFromComposer asserts plan 17 §F3: the
// status bar paints its own surface (BgPanel, opencode's tinted "status" lift,
// theme.ts:514-519), distinct from the composer's BgElev so the two read as
// separate chrome rows.
func TestStatusBar_OwnBackgroundDistinctFromComposer(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	if got, want := m.statusBarBackground(), m.styles.P.BgPanel; got != want {
		t.Fatalf("statusBarBackground = %q, want BgPanel %q", got, want)
	}
	if m.statusBarBackground() == m.composerBackground() {
		t.Fatalf("status bar bg (%q) should differ from composer bg (%q)",
			m.statusBarBackground(), m.composerBackground())
	}
}

// TestStatusBar_ExitMode asserts the two-press ctrl+c quit guard: first press
// shows the hint (no red "Exit" chip), second quits. Any other key cancels.
func TestStatusBar_ExitMode(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})

	armed, _ := step(t, m, key("ctrl+c"))
	if !armed.exiting {
		t.Fatal("first ctrl+c on empty composer should arm the exit guard")
	}
	view := stripANSI(armed.composerView())
	if strings.Contains(view, "Exit") {
		t.Fatalf("armed composer must not show a red Exit chip\nview: %s", view)
	}
	if !strings.Contains(view, "press ctrl+c again to exit") {
		t.Fatalf("armed composer should show the exit hint\nview: %s", view)
	}
	if got, want := armed.modeColor(armed.styles.P), armed.styles.P.Blue; got != want {
		t.Fatalf("armed modeColor = %q, want Build blue %q (not Red)", got, want)
	}
	if armed.modeName() != "Build" {
		t.Fatalf("armed modeName = %q, want Build", armed.modeName())
	}

	_, quitCmd := step(t, armed, key("ctrl+c"))
	if quitCmd == nil {
		t.Fatal("second ctrl+c should quit (non-nil cmd)")
	}
}

// TestStatusBar_ExitMode_CancelledByKey asserts the armed exit guard is
// cancelled by any non-ctrl+c keypress and by the 5s exitTickMsg.
func TestStatusBar_ExitMode_CancelledByKey(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	armed, _ := step(t, m, key("ctrl+c"))
	if !armed.exiting {
		t.Fatal("setup: first ctrl+c should arm the exit guard")
	}
	cancelled, _ := step(t, armed, key("x"))
	if cancelled.exiting {
		t.Fatal("a non-ctrl+c keypress should cancel the armed exit guard")
	}
	if strings.Contains(stripANSI(cancelled.composerView()), "press ctrl+c again to exit") {
		t.Fatal("composer should drop the exit hint after the guard is cancelled")
	}

	m2 := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m2, _ = step(t, m2, tea.WindowSizeMsg{Width: 80, Height: 24})
	armed2, _ := step(t, m2, key("ctrl+c"))
	if !armed2.exiting {
		t.Fatal("setup: first ctrl+c should arm the exit guard")
	}
	timed, _ := step(t, armed2, exitTickMsg{})
	if timed.exiting {
		t.Fatal("exitTickMsg should cancel the armed exit guard")
	}
}

// TestStatusBar_ExitMode_CancelledByCtrlX pins clearing the exit guard on
// ctrl+x (leader arm) without leaving a stale hint in the footer cache.
func TestStatusBar_ExitMode_CancelledByCtrlX(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	armed, _ := step(t, m, key("ctrl+c"))
	if !armed.exiting {
		t.Fatal("setup: first ctrl+c should arm the exit guard")
	}
	footer := stripANSI(armed.footerRendered)
	if !strings.Contains(footer, "press ctrl+c again to exit") {
		t.Fatalf("armed footer should show the exit hint:\n%s", footer)
	}
	if strings.Contains(footer, "Exit") {
		t.Fatalf("armed footer must not show Exit:\n%s", footer)
	}

	cleared, _ := step(t, armed, key("ctrl+x"))
	if cleared.exiting {
		t.Fatal("ctrl+x should clear the exit guard")
	}
	if !cleared.leader {
		t.Fatal("ctrl+x should arm the leader (which-key)")
	}
	footer = stripANSI(cleared.footerRendered)
	if strings.Contains(footer, "press ctrl+c again to exit") {
		t.Fatalf("footer still shows exit hint after ctrl+x:\n%s", footer)
	}
}

// TestComposer_Placeholder asserts plan 17 §F4: the composer shows opencode's
// placeholder text — `Ask anything... "Fix a TODO in the codebase"` before a
// session is open (opencode footer.prompt.tsx:289-293), and
// `Run a command... "git status"` while in `!` shell mode
// (footer.prompt.tsx:285-286).
func TestComposer_Placeholder(t *testing.T) {
	// Splash / no session → the opencode first-prompt placeholder. Update()
	// writes composerPlaceholder() to m.input.Placeholder each frame, so the
	// textarea (the empty composer) shows it.
	m := NewV2(Config{URL: "http://x"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	ph := m.composerPlaceholder()
	if !strings.Contains(ph, `Ask anything...`) {
		t.Fatalf("splash placeholder should be opencode's \"Ask anything...\" text, got %q", ph)
	}
	if !strings.Contains(ph, "Fix a TODO") {
		t.Fatalf("splash placeholder should quote a TODO example, got %q", ph)
	}
	if m.input.Placeholder != ph {
		t.Fatalf("Update should set m.input.Placeholder to %q, got %q", ph, m.input.Placeholder)
	}

	// Shell mode → the run-a-command placeholder.
	m2 := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m2, _ = step(t, m2, tea.WindowSizeMsg{Width: 80, Height: 24})
	m2, _ = step(t, m2, key("!")) // enter shell mode
	if !m2.shellMode {
		t.Fatal("setup: `!` on an empty composer should enter shell mode")
	}
	ph2 := m2.composerPlaceholder()
	if !strings.Contains(ph2, "Run a command") {
		t.Fatalf("shell-mode placeholder should be \"Run a command...\", got %q", ph2)
	}
	if !strings.Contains(ph2, "git status") {
		t.Fatalf("shell-mode placeholder should quote a git status example, got %q", ph2)
	}
	if m2.input.Placeholder != ph2 {
		t.Fatalf("Update should set m.input.Placeholder to %q in shell mode, got %q", ph2, m2.input.Placeholder)
	}
}
