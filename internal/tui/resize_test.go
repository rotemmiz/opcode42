package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/hinshun/vt10x"
)

// TestWindowSize_IdenticalIsNoop pins the cheap fast path: a duplicate
// WindowSizeMsg must not rebuild bodyLines or schedule a settle tick.
func TestWindowSize_IdenticalIsNoop(t *testing.T) {
	m := seededSessionModel(t)
	finalizeReasoning(&m)
	m.ensureMDCache()
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 60})
	if len(m.bodyLines) == 0 {
		t.Fatal("expected settled bodyLines after first size")
	}
	body := m.bodyLines
	footer := m.footerRendered
	gen := m.resizeGen

	m2, cmd := m.Update(tea.WindowSizeMsg{Width: 100, Height: 60})
	got := m2.(Model)
	if cmd != nil {
		t.Fatal("identical WindowSizeMsg must not schedule work")
	}
	if got.resizePending {
		t.Fatal("identical WindowSizeMsg must not arm a settle tick")
	}
	if got.resizeGen != gen {
		t.Fatalf("resizeGen bumped on identical size: %d → %d", gen, got.resizeGen)
	}
	if len(got.bodyLines) == 0 || &got.bodyLines[0] != &body[0] {
		t.Fatal("bodyLines rebuilt on identical WindowSizeMsg")
	}
	if got.footerRendered != footer {
		t.Fatal("footerRendered changed on identical WindowSizeMsg")
	}
}

// TestWindowSize_StormCoalescesBodyRebuild feeds intermediate sizes via
// Update (not step) so settle ticks are not flushed, then commits once.
// Only the final settle may replace bodyLines.
func TestWindowSize_StormCoalescesBodyRebuild(t *testing.T) {
	m := seededSessionModel(t)
	finalizeReasoning(&m)
	m.ensureMDCache()
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 40})
	if len(m.bodyLines) == 0 {
		t.Fatal("expected bodyLines after initial size")
	}
	body0 := m.bodyLines

	// Drag storm: three intermediate sizes, no settle flush.
	next, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 42})
	m = next.(Model)
	next, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 44})
	m = next.(Model)
	next, cmd := m.Update(tea.WindowSizeMsg{Width: 110, Height: 46})
	m = next.(Model)

	if !m.resizePending {
		t.Fatal("expected a pending settle after the storm")
	}
	if cmd == nil {
		t.Fatal("expected resizeSettleCmd after the latest size")
	}
	if len(m.bodyLines) == 0 || &m.bodyLines[0] != &body0[0] {
		t.Fatal("bodyLines rebuilt during the storm — settle must coalesce")
	}
	if m.width != 110 || m.height != 46 {
		t.Fatalf("geometry not tracking latest size: %dx%d", m.width, m.height)
	}
	// Footer tracks immediately so the composer width is correct mid-drag.
	if m.footerRendered == "" {
		t.Fatal("footer should re-render immediately during the storm")
	}

	gen := m.resizeGen
	// A stale settle (superseded gen) must not commit.
	stale, _ := m.Update(resizeSettleMsg{gen: gen - 1})
	m = stale.(Model)
	if !m.resizePending {
		t.Fatal("stale settle cleared resizePending")
	}
	if &m.bodyLines[0] != &body0[0] {
		t.Fatal("stale settle rebuilt bodyLines")
	}

	settled, _ := m.Update(resizeSettleMsg{gen: gen})
	m = settled.(Model)
	if m.resizePending {
		t.Fatal("settle left resizePending set")
	}
	if len(m.bodyLines) == 0 {
		t.Fatal("settle produced empty bodyLines")
	}
	if &m.bodyLines[0] == &body0[0] {
		t.Fatal("settle did not rebuild bodyLines at the final width")
	}
	// Late Tick after apply is a no-op.
	again, cmd := m.Update(resizeSettleMsg{gen: gen})
	m = again.(Model)
	if cmd != nil {
		t.Fatal("late settle after apply must be a no-op")
	}
	if m.resizePending {
		t.Fatal("late settle re-armed resizePending")
	}
}

// TestWindowSize_ConnectedPTYStillRerendersBody locks the former early-return
// bug: a connected PTY that needs a remote resize must not skip the layout
// rebuild. Local grid updates immediately; body settles; remote PUT is owed.
func TestWindowSize_ConnectedPTYStillRerendersBody(t *testing.T) {
	m := seededSessionModel(t)
	m = m.configureNativeURL("http://x")
	finalizeReasoning(&m)
	m.ensureMDCache()
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	body0 := m.bodyLines

	cols, rows := m.ptyGridSize()
	m.pty = ptyState{
		open: true,
		id:   "pty_1", // connected → remote PUT owed on grid change
		term: vt10x.New(vt10x.WithSize(cols, rows)),
		cols: cols,
		rows: rows,
	}

	// Taller window → more PTY rows. Use Update so we can inspect the
	// intermediate (pre-settle) state the old bug returned from.
	next, cmd := m.Update(tea.WindowSizeMsg{Width: 80, Height: 48})
	m = next.(Model)
	if m.pty.rows <= rows {
		t.Fatalf("local PTY grid did not grow: rows=%d want > %d", m.pty.rows, rows)
	}
	if !m.pendingPTYRemote {
		t.Fatal("connected PTY resize must mark pendingPTYRemote")
	}
	if !m.resizePending {
		t.Fatal("connected PTY resize must still schedule layout settle (not early-return)")
	}
	if cmd == nil {
		t.Fatal("expected resizeSettleCmd, not a bare remote PUT return")
	}
	if len(m.bodyLines) == 0 || &m.bodyLines[0] != &body0[0] {
		t.Fatal("body should wait for settle even with a connected PTY")
	}

	settled, remote := m.Update(resizeSettleMsg{gen: m.resizeGen})
	m = settled.(Model)
	if m.resizePending || m.pendingPTYRemote {
		t.Fatal("settle must clear resizePending and pendingPTYRemote")
	}
	if remote == nil {
		t.Fatal("settle must flush the coalesced remote PTY resize cmd")
	}
	if len(m.bodyLines) == 0 || &m.bodyLines[0] == &body0[0] {
		t.Fatal("settle must rebuild bodyLines after a connected-PTY resize")
	}
	if m.footerHeight <= 0 || m.footerRendered == "" {
		t.Fatal("footer missing after settle")
	}
}

func TestWindowSize_QueuesBehindInFlightPTYResize(t *testing.T) {
	m := withPTY()
	m.pty.id, m.pty.gen = "pty_1", 3
	m, first := step(t, m, tea.WindowSizeMsg{Width: 80, Height: 48})
	if first == nil || !m.pty.resizing {
		t.Fatal("first settled resize should send a remote update")
	}

	m, second := step(t, m, tea.WindowSizeMsg{Width: 100, Height: 50})
	if second != nil || !m.pendingPTYRemote || !m.pty.resizing {
		t.Fatal("second settled resize must wait for the first request")
	}
	m, stale := step(t, m, ptyResizedMsg{gen: 2})
	if stale != nil || !m.pty.resizing || !m.pendingPTYRemote {
		t.Fatal("a completion for a closed pane must leave the active resize queued")
	}
	m, queued := step(t, m, ptyResizedMsg{gen: 3})
	if queued == nil || !m.pty.resizing || m.pendingPTYRemote {
		t.Fatal("completion of the first request must send the latest size")
	}
	m, done := step(t, m, ptyResizedMsg{gen: 3})
	if done != nil || m.pty.resizing {
		t.Fatal("completion at the latest size should return to idle")
	}
}
