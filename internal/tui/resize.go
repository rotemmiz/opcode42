package tui

import (
	"time"

	tea "charm.land/bubbletea/v2"
)

// resizeSettlePeriod is how long we wait after the latest WindowSizeMsg before
// rebuilding the pre-rendered body/sidebar. Intermediate sizes during a
// terminal-drag storm are dropped via resizeGen. Geometry (canvas, composer
// width, local PTY grid, footer) still updates immediately so the chrome
// tracks the drag; only the O(transcript) body rebuild is coalesced.
const resizeSettlePeriod = 75 * time.Millisecond

// resizeSettleMsg fires after resizeSettlePeriod of quiet. gen must match
// m.resizeGen or the tick is stale (superseded by a newer WindowSizeMsg).
type resizeSettleMsg struct{ gen int }

func resizeSettleCmd(gen int) tea.Cmd {
	return tea.Tick(resizeSettlePeriod, func(time.Time) tea.Msg {
		return resizeSettleMsg{gen: gen}
	})
}

// applyWindowSize handles tea.WindowSizeMsg: no-op on identical size, apply
// geometry immediately, coalesce the expensive body rebuild (+ remote PTY
// resize) onto a trailing settle tick. The first positive size still renders
// fully immediately so initial paint isn't delayed by the settle period.
func (m Model) applyWindowSize(msg tea.WindowSizeMsg) (Model, tea.Cmd) {
	if msg.Width == m.width && msg.Height == m.height && m.frameCanvas != nil {
		return m, nil
	}
	first := m.width <= 0 || m.height <= 0 || m.frameCanvas == nil
	m.width, m.height = msg.Width, msg.Height
	m = m.ensureFrameCanvas()
	m = m.resizeComposer()

	// Local PTY grid tracks layout immediately; the daemon PUT is coalesced
	// with the settle tick so drag storms don't spam PUT /pty/{id}.
	if m.applyPTYGridSize() {
		m.pendingPTYRemote = true
	}

	if first {
		m.resizePending = false
		m = m.rerenderFull()
		remote := m.flushPTYResize()
		return m, remote
	}

	// Composer/status must track the new width immediately; body/sidebar wait.
	m = m.rerenderFooter()
	m.resizeGen++
	m.resizePending = true
	return m, resizeSettleCmd(m.resizeGen)
}

// applyResizeSettle commits a coalesced resize: full body/sidebar/footer
// rebuild plus any pending remote PTY resize. No-op when superseded or
// already applied (e.g. unit-test flush raced the Tick).
func (m Model) applyResizeSettle(msg resizeSettleMsg) (Model, tea.Cmd) {
	if msg.gen != m.resizeGen || !m.resizePending {
		return m, nil
	}
	m.resizePending = false
	m = m.rerenderFull()
	remote := m.flushPTYResize()
	return m, remote
}
