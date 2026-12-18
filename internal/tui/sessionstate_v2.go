package tui

import (
	"encoding/json"
	"slices"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeSessionState struct {
	model   promptModel
	agent   string
	revert  string
	updated float64
}

type nativeDraftKey struct {
	session   string
	workspace string
}

type nativeDraftContent struct {
	text     string
	files    []pendingFile
	mentions []nativeMention
	pastes   []pastePart
}

func (d nativeDraftContent) matches(other nativeDraftContent) bool {
	return d.text == other.text && sameNativeFiles(d.files, other.files) &&
		slices.Equal(d.mentions, other.mentions) && slices.Equal(d.pastes, other.pastes)
}

func (m Model) nativeComposerContent() nativeDraftContent {
	return nativeDraftContent{m.input.Value(), m.pendingFiles, m.nativeMentions, m.pasteParts}
}

func (m Model) snapshotNativeDraft() nativeSessionDraft {
	content := m.nativeComposerContent()
	content.files = slices.Clone(content.files)
	content.mentions = slices.Clone(content.mentions)
	content.pastes = slices.Clone(content.pastes)
	return nativeSessionDraft{content, m.model, m.agent, m.nativeModelPicked, m.nativeAgentPicked}
}

type nativeSessionDraft struct {
	nativeDraftContent
	model     promptModel
	agent     string
	pickModel bool
	pickAgent bool
}

func (m Model) nativeDraftKey(session string) nativeDraftKey {
	if session != "" {
		return nativeDraftKey{session: session}
	}
	return nativeDraftKey{workspace: m.cfg.Directory}
}

func (m Model) saveNativeDraft(session string) Model {
	if m.nativeDrafts == nil {
		m.nativeDrafts = make(map[nativeDraftKey]nativeSessionDraft)
	}
	key := m.nativeDraftKey(session)
	m.nativeDrafts[key] = m.snapshotNativeDraft()
	return m
}

// Acknowledge the originating snapshot after admission, even if the user
// moved to a different session before the server replied.
func (m Model) acknowledgeNativeDraft(key nativeDraftKey, sent nativeSessionDraft, appliedSelections bool) Model {
	if draft, saved := m.nativeDrafts[key]; saved {
		if draft.matches(sent.nativeDraftContent) {
			draft.nativeDraftContent = nativeDraftContent{}
		}
		if appliedSelections && sent.pickModel && sent.model == draft.model {
			draft.pickModel = false
		}
		if appliedSelections && sent.pickAgent && sent.agent == draft.agent {
			draft.pickAgent = false
		}
		m.nativeDrafts[key] = draft
	}
	if key != m.nativeDraftKey(m.cfg.SessionID) {
		return m
	}
	if m.nativeComposerContent().matches(sent.nativeDraftContent) {
		m.input.Reset()
		m.pendingFiles, m.pasteParts, m.nativeMentions = nil, nil, nil
		m = m.resizeComposer()
	}
	if appliedSelections && sent.pickModel && sent.model == m.model {
		m.nativeModelPicked = false
	}
	if appliedSelections && sent.pickAgent && sent.agent == m.agent {
		m.nativeAgentPicked = false
	}
	return m
}

func (m Model) syncNativeSession() tea.Cmd {
	return tea.Batch(m.loadNativeHistory(m.cfg.SessionID, ""), m.requestNativeSessionInfo(),
		m.requestNativeChildren(), m.requestNativePermissions(), m.requestNativeForms())
}

func (m Model) restoreNativeDraft(session string) Model {
	draft := m.nativeDrafts[m.nativeDraftKey(session)]
	m.input.SetValue(draft.text)
	m.input.CursorEnd()
	m.pendingFiles, m.nativeMentions, m.pasteParts = slices.Clone(draft.files), slices.Clone(draft.mentions), slices.Clone(draft.pastes)
	m.nativeModelPicked, m.nativeAgentPicked = draft.pickModel, draft.pickAgent
	m.model, m.agent, m.revertMessageID = promptModel{}, "", ""
	if row := m.currentSession(); row != nil {
		m.model, m.agent, m.revertMessageID = row.native.model, row.native.agent, row.native.revert
	}
	if draft.pickModel {
		m.model = draft.model
	}
	if draft.pickAgent {
		m.agent = draft.agent
	}
	m.ac = autocomplete{}
	m.histIdx = -1
	m.shellMode = false
	return m.resizeComposer()
}

type nativeSessionInfoMsg struct {
	client   *openv2.Client
	id       string
	epoch    uint64
	revision uint64
	session  Session
	err      error
}

func (m Model) requestNativeSessionInfo() tea.Cmd {
	if m.native == nil || m.cfg.SessionID == "" {
		return nil
	}
	return func() tea.Msg {
		row, err := m.native.Session(m.ctx, m.cfg.SessionID)
		return nativeSessionInfoMsg{client: m.native, id: m.cfg.SessionID, epoch: m.nativeHistoryEpoch,
			revision: m.nativeSessionRevision, session: nativeSession(row), err: err}
	}
}

func (m Model) nativeSessionInfoResult(msg nativeSessionInfoMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.id != m.cfg.SessionID || msg.epoch != m.nativeHistoryEpoch || msg.err != nil {
		return m, nil
	}
	if msg.revision != m.nativeSessionRevision {
		return m, m.requestNativeSessionInfo()
	}
	m = m.applyNativeSessionState(msg.session)
	return m.rerenderFull(), nil
}

func (m Model) applyNativeSessionState(row Session) Model {
	if row.ID == "" || row.ID != m.cfg.SessionID {
		return m
	}
	m.store.sessions = upsertSession(m.store.sessions, row)
	m.store.version++
	m.revertMessageID = row.native.revert
	if !m.nativeModelPicked && row.native.model.ok() {
		m.model = row.native.model
	}
	if !m.nativeAgentPicked {
		m.agent = row.native.agent
	}
	return m
}

func (m Model) rememberNativeRevert(id, checkpoint string) Model {
	for _, row := range m.store.sessions {
		if row.ID == id {
			row.native.revert = checkpoint
			m.store.sessions = upsertSession(m.store.sessions, row)
			m.store.version++
			break
		}
	}
	if id == m.cfg.SessionID {
		m.revertMessageID = checkpoint
		m.nativeSessionRevision++
	}
	return m
}

func (m Model) nativeSelectionFrame(event openv2.Event) Model {
	var data struct {
		SessionID string        `json:"sessionID"`
		Agent     string        `json:"agent"`
		Model     *openv2.Model `json:"model"`
	}
	if json.Unmarshal(event.Data, &data) != nil || data.SessionID == "" {
		return m
	}
	index := indexOfSession(m.store.sessions, data.SessionID)
	if index < 0 {
		return m
	}
	row := m.store.sessions[index]
	if event.Type == "session.model.selected" && data.Model != nil {
		row.native.model = promptModel{Provider: data.Model.ProviderID, Model: data.Model.ID, Variant: data.Model.Variant}
	}
	if event.Type == "session.agent.selected" && data.Agent != "" {
		row.native.agent = data.Agent
	}
	if data.SessionID == m.cfg.SessionID {
		m.nativeSessionRevision++
		m = m.applyNativeSessionState(row)
	} else {
		m.store.sessions = upsertSession(m.store.sessions, row)
		m.store.version++
	}
	return m.rerenderFull()
}
