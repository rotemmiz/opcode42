package tui

import "github.com/rotemmiz/opcode42/internal/tui/theme"

// agentItem is one selectable agent in the agent switcher.
type agentItem struct {
	name string
	mode string // "primary" | "subagent"
	desc string
}

// agentSelIndex is the position of the active agent in the list (0 when unset),
// so the switcher opens pre-highlighted.
func (m Model) agentSelIndex() int {
	for i, a := range m.agents {
		if a.name == m.agent {
			return i
		}
	}
	return 0
}

// cycleableAgents are the agents tab/shift+tab walk (opencode local.tsx:
// mode !== "subagent" && !hidden). Hidden agents are already dropped by
// nativeAgentChoices; subagents stay out of the Build↔Plan cycle.
func (m Model) cycleableAgents() []agentItem {
	out := make([]agentItem, 0, len(m.agents))
	for _, a := range m.agents {
		if a.mode == "subagent" {
			continue
		}
		out = append(out, a)
	}
	return out
}

// cycleAgent moves ±1 through cycleableAgents (tab / shift+tab /
// agent.cycle[.reverse]). Empty list leaves the model unchanged so the
// caller can request the agent catalog.
func (m Model) cycleAgent(dir int) Model {
	list := m.cycleableAgents()
	if len(list) == 0 {
		return m
	}
	m.nativeAgentPicked = m.nativeMode
	cur := -1
	for i, a := range list {
		if a.name == m.agent {
			cur = i
			break
		}
	}
	if cur < 0 {
		// Active agent isn't cycleable (e.g. a subagent) — land on the
		// first/last primary rather than pretending we were already at 0.
		if dir < 0 {
			m.agent = list[len(list)-1].name
		} else {
			m.agent = list[0].name
		}
		return m
	}
	next := cur + dir
	if next < 0 {
		next = len(list) - 1
	}
	if next >= len(list) {
		next = 0
	}
	m.agent = list[next].name
	return m
}

func (m Model) themePalette(name string, dark bool) (theme.Palette, bool) {
	for _, local := range m.localThemes {
		if local.Name == name {
			return local.ForMode(dark), true
		}
	}
	return theme.ByNameForMode(name, dark)
}

func (m Model) themeChoices() []theme.Named {
	palettes := theme.PalettesForMode(!m.nativeMode || m.termDark)
	for _, local := range m.localThemes {
		palettes = append(palettes, theme.Named{Name: local.Name, Palette: local.ForMode(m.termDark)})
	}
	return palettes
}

// themeSelIndex is the position of the active theme in the registry.
func (m Model) themeSelIndex() int {
	for i, n := range m.themeChoices() {
		if n.Name == m.themeName {
			return i
		}
	}
	return 0
}
