package tui

import (
	"encoding/json"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func (m Model) requestDiff(source diffSource, from string) tea.Cmd {
	if !m.nativeMode {
		return loadDiffCmd(m.ctx, m.client, m.cfg.SessionID, m.diffDirectory(), source, m.diff.gen)
	}
	if m.native == nil {
		return nil
	}
	directory := m.diffDirectory()
	return func() tea.Msg {
		var files []openv2.FileDiff
		var err error
		if source == sourceWorkingTree {
			files, err = m.native.WorkspaceDiff(m.ctx, directory)
		} else {
			files, err = m.native.SessionDiff(m.ctx, m.cfg.SessionID, from)
		}
		result := make([]SnapshotFileDiff, 0, len(files))
		for _, f := range files {
			result = append(result, SnapshotFileDiff{File: f.File, Patch: f.Patch, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions})
		}
		return m.ownNativeRoute(diffLoadedMsg{gen: m.diff.gen, files: result, err: err})
	}
}

func (m Model) openNativeTurnDiff(message string) (Model, tea.Cmd) {
	m.diff = diffState{open: true, loading: true, source: sourceSession, turnID: message, showTree: !m.diffTreeHidden,
		unified: m.clientCLI.Diffs.View == "unified", folded: map[int]bool{}}
	return m.reloadDiff()
}

type nativeRevertAction int

const (
	stageNativeRevert nativeRevertAction = iota
	clearNativeRevert
	commitNativeRevert
)

type nativeRevertMsg struct {
	client  *openv2.Client
	session string
	action  nativeRevertAction
	staged  openv2.SessionRevert
	err     error
}

func (m Model) requestRevert(action nativeRevertAction, message string) tea.Cmd {
	if !m.nativeMode {
		if action == clearNativeRevert {
			return unrevertCmd(m.ctx, m.client, m.cfg.SessionID)
		}
		return revertCmd(m.ctx, m.client, m.cfg.SessionID, message)
	}
	if m.native == nil || m.cfg.SessionID == "" {
		return nil
	}
	return func() tea.Msg {
		result := nativeRevertMsg{client: m.native, session: m.cfg.SessionID, action: action}
		switch action {
		case stageNativeRevert:
			result.staged, result.err = m.native.StageRevert(m.ctx, m.cfg.SessionID, message, true)
		case clearNativeRevert:
			result.err = m.native.ClearRevert(m.ctx, m.cfg.SessionID)
		case commitNativeRevert:
			result.err = m.native.CommitRevert(m.ctx, m.cfg.SessionID)
		}
		return result
	}
}

func (m Model) nativeRevertResult(msg nativeRevertMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.session != m.cfg.SessionID {
		return m, nil
	}
	if msg.err != nil {
		m.status = "revert failed: " + msg.err.Error()
		return m.rerenderChrome(), nil
	}
	switch msg.action {
	case stageNativeRevert:
		m = m.rememberNativeRevert(msg.session, msg.staged.MessageID)
		m.status = "revert staged"
		m = m.openModal(modalStagedRevert, 0)
	case clearNativeRevert:
		m = m.rememberNativeRevert(msg.session, "")
		m.status = "staged revert cleared"
	case commitNativeRevert:
		m = m.rememberNativeRevert(msg.session, "")
		m.status = "staged revert committed"
		m = m.resetNativeHistoryAfterRevert(msg.session)
		return m.rerenderFull(), m.readSessionHistory(msg.session)
	}
	return m.rerenderFull(), nil
}

func (m Model) resetNativeHistoryAfterRevert(session string) Model {
	m.nativeHistoryCursor = ""
	m.nativeHistoryEpoch++
	m.store = m.store.replaceHistory(session, nil)
	m.store.version++
	return m
}

func (m Model) nativeRevertFrame(event openv2.Event) (Model, tea.Cmd) {
	var data struct {
		SessionID string               `json:"sessionID"`
		Revert    openv2.SessionRevert `json:"revert"`
	}
	if json.Unmarshal(event.Data, &data) != nil || data.SessionID == "" {
		return m, nil
	}
	switch event.Type {
	case "session.revert.staged":
		m = m.rememberNativeRevert(data.SessionID, data.Revert.MessageID)
	case "session.revert.cleared":
		m = m.rememberNativeRevert(data.SessionID, "")
	case "session.revert.committed":
		m = m.rememberNativeRevert(data.SessionID, "")
		if data.SessionID != m.cfg.SessionID {
			m.store = m.store.replaceHistory(data.SessionID, nil)
			return m, nil
		}
		m = m.resetNativeHistoryAfterRevert(data.SessionID)
		return m.rerenderFull(), m.readSessionHistory(data.SessionID)
	}
	return m.rerenderFull(), nil
}
