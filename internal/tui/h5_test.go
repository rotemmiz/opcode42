package tui

import (
	"slices"
	"strings"
	"testing"
)

func TestMCPStatusInSidebarAndModal(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen, m.width, m.height = ScreenSession, 140, 30
	m.store.sessions = []Session{{ID: "ses_1", Title: "S"}}

	if plain := stripANSI(m.sidebarView()); strings.Contains(plain, "MCP") {
		t.Fatalf("sidebar shows an empty MCP section:\n%s", plain)
	}

	m, _ = step(t, m, mcpLoadedMsg{items: []mcpItem{
		{Name: "github", Status: "connected"},
		{Name: "broken", Status: "failed"},
	}})
	plain := stripANSI(m.sidebarView())
	for _, want := range []string{"MCP", "github  Connected", "broken  Failed"} {
		if !strings.Contains(plain, want) {
			t.Errorf("sidebar missing %q in:\n%s", want, plain)
		}
	}

	m = m.openModal(modalMCP, 0)
	title, rows, _ := m.modalItems()
	if title != "MCP servers" || !slices.Equal(rows, []string{"github  connected", "broken  failed"}) {
		t.Fatalf("MCP modal title = %q, rows = %v", title, rows)
	}
}
