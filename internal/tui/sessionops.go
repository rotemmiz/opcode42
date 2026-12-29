package tui

import tea "charm.land/bubbletea/v2"

type (
	renamedMsg struct {
		session Session
		err     error
	}
	summarizedMsg struct{ err error }
	abortedMsg    struct{ err error }
	forkedMsg     struct {
		session Session
		prompt  string // composer text restored after an anchored fork
		err     error
	}
)

// openRename opens the rename text-input overlay for the current session
// (plan 08f H1a — ctrl+r / palette Rename / future slash).
func (m Model) openRename() (Model, tea.Cmd) {
	if m.cfg.SessionID == "" {
		m.status = "no session to rename"
		m = m.rerenderChrome()
		return m, nil
	}
	m.modal = modalRename
	if cur := m.currentSession(); cur != nil {
		m.renameInput.SetValue(cur.Title)
	}
	m.renameInput.CursorEnd()
	m.renameInput.Focus()
	return m, nil
}

// confirmDeleteSession implements the two-press ctrl+d delete guard
// (plan 08f H1a). First press arms; second deletes.
func (m Model) confirmDeleteSession() (Model, tea.Cmd) {
	if m.cfg.SessionID == "" {
		m.status = "no session to delete"
		m = m.rerenderChrome()
		return m, nil
	}
	if m.deleting {
		m.deleting = false
		m.status = "deleting…"
		m = m.rerenderChrome()
		return m, m.deleteSession(m.cfg.SessionID)
	}
	m.deleting = true
	m.status = "press ctrl+d again to delete session"
	m = m.rerenderChrome()
	return m, exitTickCmd() // auto-cancel after 5s (same timer as exit guard)
}

func (m Model) sessionSharingUnavailable() (Model, tea.Cmd) {
	m.status = "Session sharing is unavailable on OpenCode V2"
	return m.rerenderChrome(), nil
}

// copyTranscript copies the full open-session transcript to the clipboard
// (plan 08f H1a /export + /copy).
func (m Model) copyTranscript() (Model, tea.Cmd) {
	txt := m.formatTranscript()
	if txt == "" {
		m.status = "nothing to copy"
		m = m.rerenderChrome()
		return m, nil
	}
	return m, copyClipboardCmd(txt, m.osc52Enabled)
}
