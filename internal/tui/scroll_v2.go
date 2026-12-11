package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/rotemmiz/opcode42/scrollregion"
)

// rerenderNativeTranscript keeps the same top row when a frame or a fresh
// history read changes the transcript below it. The scroll region counts lines
// hidden below the viewport, so an unchanged offset would move the view.
func (m Model) rerenderNativeTranscript() Model {
	if m.screen != ScreenSession || m.scroll.AtTail() || m.scroll.PinnedToTop() {
		return m.rerenderFull()
	}
	previous := m.bodyLines
	oldMax := scrollregion.MaxOffset(len(previous), m.scrollBodyHeight())
	// A taller terminal can leave a manual offset past the visible top.
	top := oldMax - min(m.scroll.Offset, oldMax)
	m = m.rerenderFull()
	newMax := scrollregion.MaxOffset(len(m.bodyLines), m.scrollBodyHeight())
	if newMax != oldMax && top <= len(m.bodyLines) && slices.Equal(previous[:top], m.bodyLines[:top]) {
		m.scroll.Offset = max(0, newMax-top)
	}
	return m
}

// scrollTranscript counts positive moves toward older lines. In V2, start
// from the actual viewport so PageDown and the wheel can leave Home's pinned top.
func (m *Model) scrollTranscript(lines int) {
	if lines == 0 {
		return
	}
	if m.nativeMode && m.screen == ScreenSession {
		limit := scrollregion.MaxOffset(len(m.bodyLines), m.scrollBodyHeight())
		if m.scroll.PinnedToTop() && (lines > 0 || limit == 0) {
			return
		}
		offset := min(m.scroll.Offset, limit)
		m.scroll.Offset = min(limit, max(0, offset+lines))
		return
	}
	if lines < 0 {
		m.scroll.Forward(-lines)
	} else {
		m.scroll.Back(lines)
	}
}

func (m Model) jumpToOldestMessage() (Model, tea.Cmd) {
	m.scroll.Apply(scrollregion.Top, 0, 0)
	if m.native == nil || m.nativeHistoryCursor == "" {
		return m, nil
	}
	command := m.loadNativeHistory(m.cfg.SessionID, m.nativeHistoryCursor)
	m.nativeHistoryCursor = ""
	return m.rerenderFull(), command
}
