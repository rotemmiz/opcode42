package tui

import (
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

func (m Model) paletteChoices() []paletteCmd {
	if !m.nativeMode {
		return paletteItems
	}
	query := strings.ToLower(strings.TrimSpace(m.paletteQuery))
	var choices []paletteCmd
	for _, item := range paletteItems {
		switch item.action {
		case paShare, paUnshare, paToggleSessionDirFilter, paToggleFileContext:
			continue
		}
		if strings.Contains(strings.ToLower(m.paletteLabel(item)), query) {
			choices = append(choices, item)
		}
	}
	for _, item := range []paletteCmd{{"Choose workspace", paNativeWorkspaces}, {"Session inbox", paNativeInbox}} {
		if strings.Contains(strings.ToLower(item.label), query) {
			choices = append(choices, item)
		}
	}
	return choices
}

func (m Model) editPaletteQuery(msg tea.KeyMsg) (Model, bool) {
	switch msg.String() {
	case "backspace":
		_, size := utf8.DecodeLastRuneInString(m.paletteQuery)
		return m.withPaletteQuery(m.paletteQuery[:len(m.paletteQuery)-size]), true
	case "/":
		if m.paletteQuery == "" {
			return m, true
		}
	}
	if text := msg.Key().Text; text != "" {
		return m.withPaletteQuery(m.paletteQuery + text), true
	}
	return m, false
}

func (m Model) withPaletteQuery(next string) Model {
	if utf8.RuneCountInString(next) > 100 {
		return m
	}
	m.paletteQuery = next
	m.modalSel, m.modalListOff = 0, 0
	return m.rerenderChrome()
}
