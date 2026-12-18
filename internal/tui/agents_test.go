package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestThemeModal_SelectChangesStyles(t *testing.T) {
	m := New(Config{URL: "http://x"})
	if m.themeName != "opcode42-dark" {
		t.Fatalf("default theme should be opcode42-dark, got %q", m.themeName)
	}
	darkBlue := m.styles.P.Blue

	m.modal, m.modalSel = modalThemes, 2 // monochrome
	next, _ := m.modalSelect()
	nm := next.(Model)
	if nm.themeName != "monochrome" {
		t.Fatalf("theme should switch to monochrome, got %q", nm.themeName)
	}
	if nm.styles.P.Blue == darkBlue {
		t.Fatal("the live styles palette should change when the theme changes")
	}
	if nm.modal != modalNone {
		t.Fatal("selecting a theme should close the modal")
	}
}

func TestThemeSwitch_RestylesComposer(t *testing.T) {
	m := New(Config{URL: "http://x"})
	darkText := m.input.Styles().Focused.Text.GetForeground()
	if darkText == nil {
		t.Fatal("composer text color should be set from the theme at startup, not terminal-default")
	}

	m.modal, m.modalSel = modalThemes, 1 // opcode42-light
	next, _ := m.modalSelect()
	nm := next.(Model)
	if nm.input.Styles().Focused.Text.GetForeground() == darkText {
		t.Fatal("composer text color should follow the theme switch")
	}
}

func TestNativeAgentsLoaded_DropsStaleSelection(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.agent = "plan"
	catalog := nativeAgentsMsg{client: m.native, location: m.promptDirectory(), agents: []openv2.CatalogAgent{
		{ID: "build", Mode: "primary"},
		{ID: "plan", Mode: "primary", Hidden: true},
	}}
	m, _ = step(t, m, catalog)
	if m.agent != "" {
		t.Fatalf("a no-longer-present agent should be cleared, got %q", m.agent)
	}
	// a still-present selection survives
	m.agent = "build"
	m, _ = step(t, m, catalog)
	if m.agent != "build" {
		t.Fatal("a still-present agent should be kept")
	}
}

func TestAgentModal_SelectSetsAgent(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.agents = []agentItem{{name: "build", mode: "primary"}, {name: "plan", mode: "primary"}}
	m.modal, m.modalSel = modalAgents, 1
	next, _ := m.modalSelect()
	if nm := next.(Model); nm.agent != "plan" || nm.modal != modalNone {
		t.Fatalf("selecting should set agent=plan and close, got agent=%q modal=%v", nm.agent, nm.modal)
	}
}

func TestAgentAndThemeSelIndex(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.agents = []agentItem{{name: "build"}, {name: "plan"}}
	m.agent = "plan"
	if got := m.agentSelIndex(); got != 1 {
		t.Fatalf("agentSelIndex = %d, want 1", got)
	}
	m.themeName = "monochrome"
	if got := m.themeSelIndex(); got != 2 {
		t.Fatalf("themeSelIndex = %d, want 2", got)
	}
}

func TestAgentCycle_TabAndShiftTab(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen = ScreenSession
	m.width, m.height = 80, 24
	m.agents = []agentItem{
		{name: "build", mode: "primary"},
		{name: "plan", mode: "primary"},
		{name: "explore", mode: "subagent"}, // skipped by cycle
	}
	m.agent = "build"

	m, _ = step(t, m, key("tab"))
	if m.agent != "plan" {
		t.Fatalf("tab: agent = %q, want plan", m.agent)
	}
	m, _ = step(t, m, key("tab"))
	if m.agent != "build" {
		t.Fatalf("tab wrap: agent = %q, want build (subagent skipped)", m.agent)
	}
	m, _ = step(t, m, key("shift+tab"))
	if m.agent != "plan" {
		t.Fatalf("shift+tab: agent = %q, want plan", m.agent)
	}
}

func TestPalette_KeepsSessionVisible(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen = ScreenSession
	m.width, m.height = 120, 40
	m.store.sessions = []Session{{ID: "ses_1", Title: "Session A"}}
	m.store.messages["ses_1"] = []Message{{ID: "msg_1", SessionID: "ses_1", Role: "user"}}
	m.store.parts["msg_1"] = []Part{{ID: "p1", MessageID: "msg_1", Type: "text", Text: "STREAM UNDER PALETTE"}}
	m = m.rerenderFull()
	m.modal, m.modalSel = modalPalette, 0

	if m.modalClassActive() {
		t.Fatal("palette must not be modalClassActive (body stays)")
	}
	plain := stripANSI(m.composeView())
	if !strings.Contains(plain, "Commands") {
		t.Fatalf("palette title missing:\n%s", plain)
	}
	if !strings.Contains(plain, "STREAM UNDER PALETTE") {
		t.Fatalf("session stream must remain visible under ctrl+p palette:\n%s", plain)
	}
}

func TestPalette_SwitchAgentOpensAgentsModal(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.serverVersion = "2.4.5"
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m, _ = step(t, m, key("ctrl+p"))
	for m.paletteChoices()[m.modalSel].action != paSwitchAgent { // walk down to "Switch agent"
		m, _ = step(t, m, key("down"))
	}
	next, cmd := step(t, m, key("enter"))
	if next.modal != modalAgents || cmd == nil {
		t.Fatalf("Switch agent should open the agents modal + load, modal=%v cmd=%v", next.modal, cmd != nil)
	}
}

func TestSlash_AgentsAndThemesBuiltins(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.serverVersion = "2.4.5"
	m.input.SetValue("/agents")
	m, _ = m.refreshAutocomplete()
	next, cmd := m.acceptSlash()
	if next.(Model).modal != modalAgents || cmd == nil {
		t.Fatal("/agents should open the agents modal + load")
	}

	m2 := New(Config{URL: "http://x"})
	m2.input.SetValue("/themes")
	m2, _ = m2.refreshAutocomplete()
	if next2, _ := m2.acceptSlash(); next2.(Model).modal != modalThemes {
		t.Fatal("/themes should open the themes modal")
	}
}
