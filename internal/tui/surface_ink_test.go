package tui

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// truecolorBgSeq is the SGR background sequence lipgloss emits for a #RRGGBB
// Color (TrueColor profile). Hex never appears literally in the rendered string.
func truecolorBgSeq(hex string) string {
	h := strings.TrimPrefix(hex, "#")
	if len(h) != 6 {
		return ""
	}
	r, err1 := strconv.ParseUint(h[0:2], 16, 8)
	g, err2 := strconv.ParseUint(h[2:4], 16, 8)
	b, err3 := strconv.ParseUint(h[4:6], 16, 8)
	if err1 != nil || err2 != nil || err3 != nil {
		return ""
	}
	return fmt.Sprintf("48;2;%d;%d;%d", r, g, b)
}

// TestSurfaceInk_ModalAndSlash_NoStreamBgSlabs asserts elevated panels
// (ctrl+p palette, "/" autocomplete) paint nested text on BgElev via
// Styles.On — not stream Bg (the black-slab bug on charcoal panels).
func TestSurfaceInk_ModalAndSlash_NoStreamBgSlabs(t *testing.T) {
	for _, themeName := range []string{"opcode42-dark", "opcode42-light", "monochrome"} {
		m := New(Config{URL: "http://x", SessionID: "ses_1"})
		m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
		m = m.applyThemeByName(themeName)
		elevBg := string(m.styles.P.BgElev)
		streamBg := string(m.styles.P.Bg)
		if elevBg == streamBg {
			continue // slab would be invisible when elev == stream
		}
		elevSeq := truecolorBgSeq(elevBg)
		streamSeq := truecolorBgSeq(streamBg)
		if elevSeq == "" || streamSeq == "" {
			t.Fatalf("%s: bad palette colors elev=%q stream=%q", themeName, elevBg, streamBg)
		}

		m = m.openModal(modalPalette, 0)
		modal := m.modalView()
		if !strings.Contains(stripANSI(modal), "esc close") {
			t.Fatalf("%s: modal missing footer hint", themeName)
		}
		if !strings.Contains(modal, elevSeq) {
			t.Fatalf("%s: modal missing elev bg seq %s", themeName, elevSeq)
		}
		// Unselected row glyphs must not be stream-Bg slabs on the elev panel.
		if strings.Count(modal, streamSeq) > 0 {
			t.Fatalf("%s: modal still paints stream bg %s on elev panel", themeName, streamSeq)
		}

		m.modal = modalNone
		m.commands = []slashItem{
			{name: "/new", desc: "Start a new session", kind: slashBuiltin},
			{name: "/sessions", desc: "Switch session", kind: slashBuiltin},
		}
		m.input.SetValue("/")
		m, _ = m.refreshAutocomplete()
		ac := m.autocompleteView()
		if ac == "" {
			t.Fatalf("%s: expected slash popup", themeName)
		}
		if !strings.Contains(ac, elevSeq) {
			t.Fatalf("%s: slash popup missing elev bg seq %s", themeName, elevSeq)
		}
		if strings.Count(ac, streamSeq) > 0 {
			t.Fatalf("%s: slash popup still paints stream bg %s", themeName, streamSeq)
		}
		if !strings.Contains(stripANSI(ac), "/sessions") {
			t.Fatalf("%s: slash missing unselected row", themeName)
		}
	}
}
