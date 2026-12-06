package tui

import (
	"cmp"
	"slices"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeLocationMsg struct {
	client    *openv2.Client
	directory string
	inner     tea.Msg
}

func (m Model) requestMCP() tea.Cmd {
	if !m.nativeMode {
		return loadMCPCmd(m.ctx, m.client)
	}
	if m.native == nil {
		return nil
	}
	directory := m.promptDirectory()
	return func() tea.Msg {
		rows, err := m.native.MCPServers(m.ctx, directory)
		items := make([]mcpItem, 0, len(rows))
		for _, row := range rows {
			items = append(items, mcpItem{Name: row.Name, Status: row.Status.Status, Error: row.Status.Error})
		}
		slices.SortFunc(items, func(a, b mcpItem) int { return cmp.Compare(a.Name, b.Name) })
		return nativeLocationMsg{m.native, directory, mcpLoadedMsg{items: items, err: err}}
	}
}

func (m Model) requestSkills() tea.Cmd {
	if !m.nativeMode {
		return loadSkillsCmd(m.ctx, m.client)
	}
	if m.native == nil {
		return nil
	}
	directory := m.promptDirectory()
	return func() tea.Msg {
		rows, err := m.native.Skills(m.ctx, directory)
		items := make([]skillItem, 0, len(rows))
		for _, row := range rows {
			items = append(items, skillItem{Name: row.Name, Description: row.Description})
		}
		slices.SortFunc(items, func(a, b skillItem) int { return cmp.Compare(a.Name, b.Name) })
		return nativeLocationMsg{m.native, directory, skillsLoadedMsg{items: items, err: err}}
	}
}
