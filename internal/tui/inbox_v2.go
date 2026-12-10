package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeInboxState struct {
	generation uint64
	loading    bool
	refresh    bool
	items      []openv2.InboxItem
	selected   openv2.InboxItem
	err        error
}

type nativeInboxMsg struct {
	client     *openv2.Client
	session    string
	generation uint64
	items      []openv2.InboxItem
	err        error
}

func (m Model) openNativeInbox() (Model, tea.Cmd) {
	if m.native == nil || m.cfg.SessionID == "" {
		m.status = "Open a session to inspect its inbox"
		cmd := m.pushToast(toastInfo, m.status)
		return m.rerenderChrome(), cmd
	}
	m.nativeInbox = nativeInboxState{generation: m.nativeInbox.generation + 1, loading: true}
	m = m.openModal(modalNativeInbox, 0)
	return m, m.readNativeInbox("", false, "")
}

func (m Model) readNativeInbox(id string, cancel bool, delivery openv2.Delivery) tea.Cmd {
	return func() tea.Msg {
		result := nativeInboxMsg{client: m.native, session: m.cfg.SessionID, generation: m.nativeInbox.generation}
		if id != "" {
			if cancel {
				result.err = m.native.CancelPrompt(m.ctx, result.session, id)
			} else {
				result.err = m.native.SetDelivery(m.ctx, result.session, id, delivery)
			}
		}
		items, err := m.native.Inbox(m.ctx, result.session)
		if result.err == nil {
			result.err = err
		}
		for _, item := range items {
			if item.SessionID == result.session {
				result.items = append(result.items, item)
			}
		}
		return result
	}
}

func (m Model) nativeInboxResult(msg nativeInboxMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.session != m.cfg.SessionID || msg.generation != m.nativeInbox.generation || m.modal != modalNativeInbox {
		return m, nil
	}
	m.nativeInbox.loading, m.nativeInbox.items, m.nativeInbox.err = false, msg.items, msg.err
	if m.nativeInbox.refresh {
		m.nativeInbox.refresh = false
		return m.refreshNativeInbox()
	}
	return m.rerenderChrome(), nil
}

func (m Model) refreshNativeInbox() (Model, tea.Cmd) {
	if m.modal != modalNativeInbox {
		return m, nil
	}
	if m.nativeInbox.loading {
		m.nativeInbox.refresh = true
		return m, nil
	}
	m.nativeInbox.generation++
	m.nativeInbox.loading = true
	return m.rerenderChrome(), m.readNativeInbox("", false, "")
}

func (m Model) nativeInboxItems() (string, []string, string) {
	inbox := m.nativeInbox
	if m.modal == modalNativeInboxAction {
		return "Queued request", []string{"Change delivery to " + string(inboxDelivery(inbox.selected)), "Cancel queued request"}, "enter apply · esc close"
	}
	var rows []string
	if inbox.loading {
		return "Session inbox", []string{"Loading…"}, "esc close"
	}
	for _, item := range inbox.items {
		name := item.Type
		if text := strings.TrimSpace(firstLine(item.Payload.Text)); text != "" {
			name = text
		}
		rows = append(rows, string(item.Delivery)+" · "+name)
	}
	if len(rows) == 0 {
		rows = []string{"No queued requests"}
	}
	footer := "enter review · esc close"
	if inbox.err != nil {
		footer = inbox.err.Error()
	}
	return "Session inbox", rows, footer
}

func inboxDelivery(item openv2.InboxItem) openv2.Delivery {
	if item.Delivery == openv2.Queue {
		return openv2.Steer
	}
	return openv2.Queue
}

func (m Model) selectNativeInbox() (tea.Model, tea.Cmd) {
	if m.nativeInbox.loading {
		return m, nil
	}
	if m.modal == modalNativeInbox {
		if m.modalSel >= len(m.nativeInbox.items) {
			return m, nil
		}
		m.nativeInbox.selected = m.nativeInbox.items[m.modalSel]
		return m.openModal(modalNativeInboxAction, 0), nil
	}
	item := m.nativeInbox.selected
	if item.SessionID != m.cfg.SessionID || item.ID == "" {
		return m, nil
	}
	cancel := m.modalSel == 1
	m.nativeInbox.loading = true
	m = m.openModal(modalNativeInbox, 0)
	return m, m.readNativeInbox(item.ID, cancel, inboxDelivery(item))
}
