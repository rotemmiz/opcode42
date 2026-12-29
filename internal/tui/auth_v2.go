package tui

import (
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
)

func (m Model) promptNativePassword() (tea.Model, tea.Cmd) {
	m.modal = modalNativeAuth
	m.nativePasswordInput = textinput.New()
	m.nativePasswordInput.Placeholder = "Password"
	m.nativePasswordInput.EchoMode = textinput.EchoPassword
	m.nativePasswordInput.SetWidth(48)
	cmd := m.nativePasswordInput.Focus()
	return m.rerenderFull(), cmd
}

func (m Model) handleNativeAuthKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.nativePasswordInput = blurInput(m.nativePasswordInput)
		m.modal = modalNone
		return m.rerenderChrome(), nil
	case "enter":
		if m.nativePasswordInput.Value() == "" {
			return m, nil
		}
		m.cfg.Password = m.nativePasswordInput.Value()
		m.nativePasswordInput = blurInput(m.nativePasswordInput)
		m.modal = modalNone
		next, cleanup, err := m.bindNativeURL(m.cfg.URL)
		if err != nil {
			m.conn, m.err, m.status = ConnError, err, err.Error()
			return m.rerenderFull(), nil
		}
		return next.rerenderFull(), tea.Batch(next.Init(), cleanup)
	}
	var cmd tea.Cmd
	m.nativePasswordInput, cmd = m.nativePasswordInput.Update(msg)
	return m, cmd
}
