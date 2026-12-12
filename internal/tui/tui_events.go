package tui

import (
	"encoding/json"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// handleTUIControlEvent returns whether it recognized the server-pushed action.
func (m Model) handleTUIControlEvent(eventType string, data json.RawMessage) (Model, tea.Cmd, bool) {
	switch eventType {
	case "tui.toast.show":
		var p struct {
			Title   string `json:"title"`
			Message string `json:"message"`
			Variant string `json:"variant"`
		}
		if !decode(data, &p) || strings.TrimSpace(p.Message) == "" {
			return m, nil, true
		}
		text := p.Message
		if t := strings.TrimSpace(p.Title); t != "" {
			text = t + ": " + text
		}
		kind := toastInfo
		switch p.Variant {
		case "success":
			kind = toastSuccess
		case "error", "warning":
			kind = toastError
		}
		cmd := m.pushToast(kind, text)
		m = m.rerenderChrome()
		return m, cmd, true

	case "tui.session.select":
		var p struct {
			SessionID string `json:"sessionID"`
		}
		if !decode(data, &p) || p.SessionID == "" {
			return m, nil, true
		}
		nm, cmd := m.openSession(p.SessionID)
		nm = nm.rerenderFull()
		return nm, cmd, true

	case "tui.prompt.append":
		var p struct {
			Text string `json:"text"`
		}
		if !decode(data, &p) || p.Text == "" {
			return m, nil, true
		}
		// insert-at-end (opencode insertText then gotoBufferEnd).
		m.input.SetValue(m.input.Value() + p.Text)
		m.input.CursorEnd()
		m = m.resizeComposer()
		m = m.rerenderChrome()
		return m, nil, true

	case "tui.command.execute":
		var p struct {
			Command string `json:"command"`
		}
		if !decode(data, &p) || p.Command == "" {
			return m, nil, true
		}
		nm, cmd := m.executeTUICommand(p.Command)
		return nm, cmd, true
	}
	return m, nil, false
}

// executeTUICommand dispatches a small registry of server-pushed command names
// (schema TuiEvent.CommandExecute literals + a few Opcode42 palette aliases).
func (m Model) executeTUICommand(name string) (Model, tea.Cmd) {
	var lines int
	switch name {
	case "session.list":
		m = m.openModal(modalSessions, 0)
		m = m.rerenderChrome()
		if m.nativeMode {
			return m, m.refreshNativeSessions()
		}
		return m, loadSessionsCmd(m.ctx, m.client)
	case "session.new":
		return m, m.createSession()
	case "session.share":
		return m.shareOrCopyLink()
	case "session.interrupt":
		if m.cfg.SessionID == "" {
			return m, nil
		}
		m.status = "interrupting…"
		m = m.rerenderChrome()
		return m, m.abortSession(m.cfg.SessionID)
	case "session.compact":
		return m.compactSession()
	case "session.background":
		return m, m.backgroundChildren()
	case "session.page.up":
		lines = max(1, m.scrollBodyHeight())
	case "session.page.down":
		lines = -max(1, m.scrollBodyHeight())
	case "session.line.up":
		lines = m.scrollLines()
	case "session.line.down":
		lines = -m.scrollLines()
	case "session.half.page.up":
		lines = m.scrollBodyHeight() / 2
	case "session.half.page.down":
		lines = -m.scrollBodyHeight() / 2
	case "session.first":
		return m.jumpToOldestMessage()
	case "session.last":
		m.scroll.ToTail()
		m = m.rerenderFull()
		return m, nil
	case "prompt.clear":
		return m.clearComposer()
	case "prompt.submit":
		next, cmd := m.submit()
		return next.(Model), cmd
	case "agent.cycle":
		if len(m.cycleableAgents()) == 0 {
			return m, m.requestAgents()
		}
		m = m.cycleAgent(+1)
		m = m.rerenderChrome()
		return m, nil
	case "agent.cycle.reverse":
		if len(m.cycleableAgents()) == 0 {
			return m, m.requestAgents()
		}
		m = m.cycleAgent(-1)
		m = m.rerenderChrome()
		return m, nil
	default:
		m.status = "unknown tui command: " + name
		m = m.rerenderChrome()
		return m, nil
	}
	m.scrollTranscript(lines)
	return m.rerenderFull(), nil
}

func (m Model) clearComposer() (Model, tea.Cmd) {
	m.input.SetValue("")
	m.pendingFiles, m.pasteParts, m.nativeMentions = nil, nil, nil
	m, command := m.resizeComposer().refreshAutocomplete()
	return m.rerenderFooter(), command
}
