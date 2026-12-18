package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

// wheelUp / wheelDown build a MouseWheelMsg with the given button, matching the
// bubbletea v2 shape (mouse.go:113: `type MouseWheelMsg Mouse`; Button is the
// only field the A2 handler routes on).
func wheelUp() tea.MouseWheelMsg   { return tea.MouseWheelMsg{Button: tea.MouseWheelUp} }
func wheelDown() tea.MouseWheelMsg { return tea.MouseWheelMsg{Button: tea.MouseWheelDown} }

// TestMouseWheel_ScrollsStream pins Plan 18 §A2: wheel up scrolls toward older
// content (Offset grows), wheel down scrolls toward newer (Offset shrinks),
// using the scrollStep=3 increment. The footer/sidebar pinning is covered by
// the canvas layer tests; here we only assert the scroll math. The down→0
// floor (plan §A acceptance: `max(0, N-M)*scrollStep`) is exercised by sending
// more down than up.
func TestMouseWheel_ScrollsStream(t *testing.T) {
	m := longSessionModel(t) // 40 messages in a 20-row viewport → scroll is meaningful
	if m.scroll.Offset != 0 || !m.scroll.AtTail() {
		t.Fatalf("initial scroll: Offset=%d want 0 (live tail)", m.scroll.Offset)
	}

	const N, M = 4, 1 // N up, then M down (M < N)
	for i := 0; i < N; i++ {
		next, _ := m.Update(wheelUp())
		m = next.(Model)
	}
	if m.scroll.Offset != N*scrollStep {
		t.Fatalf("after %d wheel-up: Offset=%d want %d", N, m.scroll.Offset, N*scrollStep)
	}
	for i := 0; i < M; i++ {
		next, _ := m.Update(wheelDown())
		m = next.(Model)
	}
	if m.scroll.Offset != (N-M)*scrollStep {
		t.Fatalf("after %d wheel-down: Offset=%d want %d", M, m.scroll.Offset, (N-M)*scrollStep)
	}

	// Floor-at-0: send more down than up so Forward floors at 0. The total
	// down count (M + extra) exceeds N, so Offset must clamp at 0, not go
	// negative (scrollregion.Region.Forward floors; plan §A acceptance).
	const extra = 6 // M_total = M + extra = 7 > N = 4
	for i := 0; i < extra; i++ {
		next, _ := m.Update(wheelDown())
		m = next.(Model)
	}
	if m.scroll.Offset != 0 {
		t.Fatalf("after %d extra wheel-down (total down=%d > up=%d): Offset=%d want 0 (Forward floors at 0)",
			extra, M+extra, N, m.scroll.Offset)
	}
}

// TestMouseWheel_IgnoredUnderModal pins Plan 18 §A2's overlay guard: when an
// overlay owns the view, the wheel must NOT touch m.scroll. The guard has 5
// cases (PTY, diff, modal, pending permission, pending form); each
// is covered by a case. Same guard expression as the key handlers.
func TestMouseWheel_IgnoredUnderModal(t *testing.T) {
	cases := []struct {
		name string
		set  func(m *Model)
	}{
		{"modal palette", func(m *Model) { m.modal = modalPalette }},
		{"focused pty", func(m *Model) { m.pty.open, m.pty.focused = true, true }},
		{"diff reviewer", func(m *Model) { m.diff.open = true }},
		{"pending permission", func(m *Model) {
			m.store.permissions = []Permission{{ID: "p1", SessionID: "ses_1", Permission: "bash"}}
		}},
		{"pending form", func(m *Model) {
			m.nativeForms = []openv2.Form{{ID: "form_1", SessionID: "ses_1"}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := longSessionModel(t)
			tc.set(&m)
			// Sanity: the overlay state the guard checks is actually set.
			if tc.name == "pending permission" && m.pendingPermission() == nil {
				t.Fatalf("setup failed: pendingPermission() nil")
			}
			if tc.name == "pending form" && m.pendingNativeForm() == nil {
				t.Fatalf("setup failed: pendingNativeForm() nil")
			}
			next, _ := m.Update(wheelUp())
			m = next.(Model)
			if m.scroll.Offset != 0 {
				t.Fatalf("%s: wheel moved scroll to Offset=%d, want 0 (overlay should swallow it)", tc.name, m.scroll.Offset)
			}
		})
	}
}

// TestMouseMode_EnabledInView pins Plan 18 §A1 + 08f H4: View() sets
// MouseMode=MouseModeAllMotion (wheel + passive hover) and keeps AltScreen on.
func TestMouseMode_EnabledInView(t *testing.T) {
	m := New(Config{URL: "http://x"})
	v := m.View()
	if v.AltScreen != true {
		t.Errorf("View().AltScreen = false, want true")
	}
	if v.MouseMode != tea.MouseModeAllMotion {
		t.Errorf("View().MouseMode = %v, want MouseModeAllMotion", v.MouseMode)
	}
}
