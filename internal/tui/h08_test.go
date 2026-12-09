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
	if got := st.Focused.CursorLine.GetBackground(); got != want {
		t.Fatalf("Focused.CursorLine bg = %v, want BgElev %v", got, want)
	}
	if got := st.Focused.CursorLine.GetForeground(); got != m.styles.P.Fg {
		t.Fatalf("Focused.CursorLine fg = %v, want Fg %v (active line must not wash out)", got, m.styles.P.Fg)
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
	m := New(Config{
		URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4",
		SessionID: "ses_golden", Directory: "/Users/rotemmiz/git/opcode42_1",
	})
	m.termDark = false
	m.screen = ScreenSession
	m.width, m.height = 100, 40
	m = m.applyThemeByName("opcode42-light")
	m.noAnim = true
	m.store.sessions = []Session{{ID: "ses_golden", Title: "Golden light session", Directory: "/Users/rotemmiz/git/opcode42_1"}}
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

// TestCanvas_EveryCellHasBg_Light guards the light-theme black-slab bug:
// composeCanvas must leave no cell with nil Bg (Fg-only styles used to slip
// through IsZero refill and render as black rectangles on light terminals).
func TestCanvas_EveryCellHasBg_Light(t *testing.T) {
	m := New(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4", SessionID: "ses_1", Directory: "/tmp/proj"})
	m.termDark = false
	m.screen = ScreenSession
	m.width, m.height = 140, 40
	m.store.sessions = []Session{
		{ID: "ses_1", Title: "Light slab guard", Directory: "/tmp/proj",
			Tokens: SessionTokens{Input: 1200, Output: 340}, Cost: 0.0123},
		{ID: "ses_child", ParentID: "ses_1", Title: "explore-child"},
	}
	m.childStatusMap = map[string]string{"ses_child": "completed"}
	m.mcpServers = []mcpItem{{Name: "filesystem", Status: "connected"}}
	m.lspServers = []lspItem{{ID: "gopls", Status: "connected", Root: "/tmp/proj"}}
	errMsg := &MsgError{Name: "ProviderError"}
	errMsg.Data.Message = "boom"
	m.store.messages["ses_1"] = []Message{
		{ID: "u1", SessionID: "ses_1", Role: "user"},
		{ID: "a1", SessionID: "ses_1", Role: "assistant", Error: errMsg},
	}
	m.store.parts["u1"] = []Part{{ID: "p1", Type: "text", Text: "hello"}}
	m.store.parts["a1"] = []Part{
		{ID: "p2", Type: "text", Text: "hi"},
		{ID: "p3", Type: "tool", Tool: "bash", CallID: "c1",
			State: []byte(`{"status":"error","error":"exit 1"}`)},
	}
	m = m.applyThemeByName("opcode42-light")
	m.noAnim = true
	canvas := m.composeCanvas()
	if canvas == nil {
		t.Fatal("nil canvas")
	}
	var nilBg int
	for y := 0; y < m.height; y++ {
		for x := 0; x < m.width; x++ {
			c := m.cellAt(canvas, x, y)
			if c == nil {
				t.Fatalf("nil cell at (%d,%d)", x, y)
			}
			if c.Style.Bg == nil {
				nilBg++
				if nilBg <= 5 {
					t.Errorf("nil Bg at (%d,%d) content=%q fg=%v", x, y, c.Content, c.Style.Fg)
				}
			}
		}
	}
	if nilBg > 0 {
		t.Fatalf("%d cells with nil Bg (light-theme black-slab regression)", nilBg)
	}
}

// TestSidebar_FooterDotUsesPanelBg asserts the green • Opcode42 footer glyph
// owns BgPanel on the light theme (not nil / stream-only via canvas refill).
func TestSidebar_FooterDotUsesPanelBg(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Directory: "/Users/rotemmiz/git/opcode42_1"})
	m.termDark = false
	m.screen = ScreenSession
	// sidebarVisible requires width >= 121.
	m.width, m.height = 140, 40
	m = m.applyThemeByName("opcode42-light")
	m.noAnim = true
	m.store.sessions = []Session{{ID: "ses_1", Title: "Footer check", Directory: m.cfg.Directory}}
	if !m.sidebarVisible() {
		t.Fatal("expected sidebar visible at 140x40")
	}
	view := m.sidebarView()
	if !strings.Contains(stripANSI(view), "Opcode42") {
		t.Fatalf("sidebar missing Opcode42 footer\n%s", stripANSI(view))
	}
	canvas := m.composeCanvas()
	want := m.styles.P.BgPanel
	found := false
	leftW := m.leftColumnWidth()
	for y := m.height - 4; y < m.height; y++ {
		for x := leftW; x < m.width; x++ {
			c := m.cellAt(canvas, x, y)
			if c == nil || c.Content != "•" {
				continue
			}
			if !colorEqual(c.Style.Bg, want) {
				t.Fatalf("footer • Bg = %v, want BgPanel %v", c.Style.Bg, want)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("footer green • not found in sidebar band")
	}
}

// TestSidebar_AgentGapUsesPanelBg: the space between ✓ and the label must be
// BgPanel, not stream Bg (unstyled " " → white slab on light sidebars).
func TestSidebar_AgentGapUsesPanelBg(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Directory: "/tmp/proj"})
	m.termDark = false
	m.screen = ScreenSession
	m.width, m.height = 140, 40
	m.store.sessions = []Session{
		{ID: "ses_1", Title: "Parent"},
		{ID: "ses_child", ParentID: "ses_1", Title: "@general subagent: explore"},
	}
	m.childStatusMap = map[string]string{"ses_child": "completed"}
	// Theme last: applyTheme rerenders sidebar into m.sidebarRendered.
	m = m.applyThemeByName("opcode42-light")
	m.noAnim = true
	canvas := m.composeCanvas()
	panel := m.styles.P.BgPanel
	stream := m.styles.P.Bg
	leftW := m.leftColumnWidth()
	found := false
	for y := 0; y < m.height; y++ {
		for x := leftW; x < m.width-1; x++ {
			c := m.cellAt(canvas, x, y)
			if c == nil || c.Content != "✓" {
				continue
			}
			gap := m.cellAt(canvas, x+1, y)
			if gap == nil {
				t.Fatal("nil cell after agent ✓")
			}
			if colorEqual(gap.Style.Bg, stream) && !colorEqual(stream, panel) {
				t.Fatalf("agent gap after ✓ used stream Bg %v (white slab); want panel %v", stream, panel)
			}
			if !colorEqual(gap.Style.Bg, panel) {
				t.Fatalf("agent gap Bg = %v, want BgPanel %v", gap.Style.Bg, panel)
			}
			found = true
			break
		}
		if found {
			break
		}
	}
	if !found {
		t.Fatal("agent ✓ not found in sidebar")
	}
}

// TestComposerModeLine_ProviderGapUsesElev: space between model and provider
// must be BgElev (bare " " was stream-white on the mode line).
func TestComposerModeLine_ProviderGapUsesElev(t *testing.T) {
	m := New(Config{URL: "http://x", Provider: "ollama-cloud", Model: "deepseek-v4-flash", SessionID: "ses_1"})
	m.termDark = false
	m.screen = ScreenSession
	m.width, m.height = 140, 40
	m.store.sessions = []Session{{ID: "ses_1", Title: "Mode gap"}}
	m = m.applyThemeByName("opcode42-light")
	m.noAnim = true
	line := m.composerModeLine(80)
	canvas := m.composeCanvas()
	elev := m.styles.P.BgElev
	stream := m.styles.P.Bg
	for y := m.height - 10; y < m.height; y++ {
		for x := 4; x < m.leftColumnWidth()-1; x++ {
			word := ""
			for i := x - 4; i <= x; i++ {
				if cc := m.cellAt(canvas, i, y); cc != nil {
					word += cc.Content
				}
			}
			if word != "flash" {
				continue
			}
			gap := m.cellAt(canvas, x+1, y)
			if gap == nil {
				t.Fatal("nil after model name")
			}
			if colorEqual(gap.Style.Bg, stream) && !colorEqual(stream, elev) {
				t.Fatalf("model/provider gap used stream Bg %v; want elev %v\nmode line: %s",
					stream, elev, stripANSI(line))
			}
			if !colorEqual(gap.Style.Bg, elev) {
				t.Fatalf("model/provider gap Bg = %v, want BgElev %v", gap.Style.Bg, elev)
			}
			return
		}
	}
	t.Fatalf("model name not found on canvas; mode line=%q", stripANSI(line))
}
