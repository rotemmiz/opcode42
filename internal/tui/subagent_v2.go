package tui

import (
	"encoding/json"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeChildrenMsg struct {
	client   *openv2.Client
	root     string
	parent   *Session
	children []Session
	err      error
}

func (m Model) nativeSessionRoot() string {
	if current := m.currentSession(); current != nil && current.ParentID != "" {
		return current.ParentID
	}
	return m.cfg.SessionID
}

func (m Model) requestNativeChildren() tea.Cmd {
	root := m.nativeSessionRoot()
	if m.native == nil || root == "" {
		return nil
	}
	needsParent := indexOfSession(m.store.sessions, root) < 0
	return func() tea.Msg {
		result := nativeChildrenMsg{client: m.native, root: root}
		if needsParent {
			parent, err := m.native.Session(m.ctx, root)
			if err != nil {
				result.err = err
				return result
			}
			row := nativeSession(parent)
			result.parent = &row
		}
		filter := openv2.SessionFilter{ParentID: root, Limit: 50}
		seen := make(map[string]bool)
		for {
			page, err := m.native.Sessions(m.ctx, filter)
			if err != nil {
				result.err = err
				return result
			}
			for _, row := range page.Data {
				if row.ParentID == root {
					result.children = append(result.children, nativeSession(row))
				}
			}
			if page.Cursor.Next == "" || seen[page.Cursor.Next] || len(page.Data) == 0 {
				return result
			}
			filter.Cursor = page.Cursor.Next
			seen[filter.Cursor] = true
		}
	}
}

func (m Model) nativeChildrenResult(msg nativeChildrenMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.root != m.nativeSessionRoot() || msg.err != nil {
		return m, nil
	}
	if msg.parent != nil {
		m.store.sessions = upsertSession(m.store.sessions, *msg.parent)
	}
	for _, child := range msg.children {
		m.store.sessions = upsertSession(m.store.sessions, child)
	}
	m.store.version++
	return m.rerenderFull(), tea.Batch(m.requestNativeForms(), m.requestNativePermissions())
}

type childMessagesLoadedMsg struct {
	childID string
	items   []wireWithParts
	err     error
}

func (m Model) readNativeChildHistory(child string) tea.Cmd {
	parent := m.cfg.SessionID
	return func() tea.Msg {
		result := childMessagesLoadedMsg{childID: child}
		row, err := m.native.Session(m.ctx, child)
		if err != nil || row.ParentID != parent {
			return nil
		}
		result.items, _, result.err = readNativeHistory(m.ctx, m.native, child, "")
		return m.ownNativeRoute(result)
	}
}

type backgroundSubagentsMsg struct {
	err error
}

func (m Model) backgroundChildren() tea.Cmd {
	if m.native == nil || m.cfg.SessionID == "" {
		return nil
	}
	return func() tea.Msg {
		err := m.native.BackgroundSubagents(m.ctx, m.cfg.SessionID)
		return m.ownNativeRoute(backgroundSubagentsMsg{err: err})
	}
}

func (m Model) nativeSessionCreatedFrame(event openv2.Event) Model {
	var data struct {
		ID       string                   `json:"sessionID"`
		ParentID string                   `json:"parentID"`
		Location openv2.LocationReference `json:"location"`
		Title    string                   `json:"title"`
		Agent    string                   `json:"agent"`
		Model    *openv2.Model            `json:"model"`
	}
	if json.Unmarshal(event.Data, &data) != nil || data.ID == "" || indexOfSession(m.store.sessions, data.ID) >= 0 {
		return m
	}
	if data.Location.Directory != m.cfg.Directory && (data.ParentID == "" || data.ParentID != m.nativeSessionRoot()) {
		return m
	}
	row := openv2.Session{ID: data.ID, ParentID: data.ParentID, Title: data.Title, Agent: data.Agent, Model: data.Model}
	row.Location.Directory = data.Location.Directory
	row.Time.Updated = event.Created
	m.store.sessions = upsertSession(m.store.sessions, nativeSession(row))
	m.store.version++
	return m.rerenderFull()
}
