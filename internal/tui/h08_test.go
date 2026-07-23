package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// Plan 08h tests — theme/composer surface, title wrap, mode line, agents.

func TestComposer_TextareaUsesBgElev(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m = m.applyThemeByName("opcode42-light")
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	st := m.input.Styles()
	want := m.styles.P.BgElev
	if got := st.Focused.Base.GetBackground(); got != want {
		t.Fatalf("Focused.Base bg = %v, want BgElev %v", got, want)
	}
	if got := st.Focused.Text.GetBackground(); got != want {
		t.Fatalf("Focused.Text bg = %v, want BgElev %v", got, want)
	}
}

func TestCanvas_ComposerCells_MatchBgElev_Light(t *testing.T) {
	m := New(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4", SessionID: "ses_1"})
	m.termDark = false
	m.screen = ScreenSession
	m.width, m.height = 100, 40
	m = m.applyThemeByName("opcode42-light")
	m.noAnim = true
	m.store.sessions = []Session{{ID: "ses_1", Title: "Light session"}}
	canvas := m.composeCanvas()
	if canvas == nil {
		t.Fatal("nil canvas")
	}
	want := m.styles.P.BgElev
	// Sample the composer band (bottom rows above the hint): look for BgElev.
	found := false
	for y := m.height - 8; y < m.height-1; y++ {
		for x := 2; x < 40; x++ {
			c := m.cellAt(canvas, x, y)
			if c == nil {
				continue
			}
			if colorEqual(c.Style.Bg, want) {
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		t.Fatalf("no composer cell with BgElev %s in the bottom band", want)
	}
}

func TestCanvas_Golden_SessionLight(t *testing.T) {
	m := New(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4", SessionID: "ses_golden"})
	m.termDark = false
	m.screen = ScreenSession
	m.width, m.height = 100, 40
	m = m.applyThemeByName("opcode42-light")
	m.noAnim = true
	m.store.sessions = []Session{{ID: "ses_golden", Title: "Golden light session"}}
	m.store.messages["ses_golden"] = []Message{
		{ID: "u1", SessionID: "ses_golden", Role: "user"},
		{ID: "a1", SessionID: "ses_golden", Role: "assistant"},
	}
	m.store.parts["u1"] = []Part{{ID: "p1", Type: "text", Text: "hello light"}}
	m.store.parts["a1"] = []Part{{ID: "p2", Type: "text", Text: "hi there"}}
	out := m.composeView()
	assertGolden(t, "canvas-session-100x40-light.txt", stripANSI(out))
}

func TestSidebar_TitleWrapsWithoutEllipsis(t *testing.T) {
	long := "Opencode TUI spec mapping & input handling for the session chrome polish"
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.width, m.height = 140, 40
	m.store.sessions = []Session{{ID: "ses_1", Title: long}}
	plain := stripANSI(m.sidebarView())
	if strings.Contains(plain, "…") {
		t.Fatalf("sidebar title should wrap, not ellipsize:\n%s", plain)
	}
	// Enough of the title must appear to prove it wasn't truncated mid-word to ….
	if !strings.Contains(plain, "Opencode TUI spec mapping") {
		t.Fatalf("sidebar missing title prefix:\n%s", plain)
	}
	if !strings.Contains(plain, "chrome polish") && !strings.Contains(plain, "session chrome") {
		// Wrapped second line should still carry the tail.
		t.Fatalf("sidebar title tail missing (expected wrap):\n%s", plain)
	}
}

func TestComposerModeLine_ShowsModelProviderVariant(t *testing.T) {
	m := New(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4", SessionID: "ses_1"})
	m.screen = ScreenSession
	m.model.Variant = "max"
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	view := stripANSI(m.composerView())
	for _, want := range []string{"Build", "claude-sonnet-4", "anthropic", "max"} {
		if !strings.Contains(view, want) {
			t.Errorf("composer mode line missing %q\n%s", want, view)
		}
	}
}

func TestComposerModeLine_NoModelPlaceholder(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen = ScreenSession
	m.model = promptModel{}
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	view := stripANSI(m.composerView())
	if !strings.Contains(view, "no model") {
		t.Fatalf("empty model should show 'no model' placeholder\n%s", view)
	}
}
