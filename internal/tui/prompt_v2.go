package tui

import (
	"crypto/rand"
	"slices"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativePromptAttempt struct {
	id       string
	session  string
	key      nativeDraftKey
	text     string
	draft    nativeSessionDraft
	mentions []openv2.PromptFile
}

type nativePromptMsg struct {
	client   *openv2.Client
	attempt  *nativePromptAttempt
	created  *Session
	admitted openv2.InboxItem
	applied  nativeSessionDraft
	err      error
}

func (m Model) submitNative() (tea.Model, tea.Cmd) {
	if m.native == nil || m.conn != Connected || m.nativeSending {
		return m, nil
	}
	text := m.composeSubmitText()
	if text == "" && len(m.pendingFiles) == 0 {
		return m, nil
	}
	if m.shellMode {
		return m.submitNativeShell(text)
	}
	key := m.nativeDraftKey(m.cfg.SessionID)
	attempt := m.nativePromptAttempts[key]
	if attempt == nil || attempt.text != text || !attempt.draft.matches(m.nativeComposerContent()) {
		attempt = &nativePromptAttempt{
			id: "msg_" + rand.Text(), session: m.cfg.SessionID, text: text, key: key,
			draft: m.snapshotNativeDraft(), mentions: nativeMentionFiles(m.nativeMentions, m.input.Value(), text),
		}
	}
	if m.nativePromptAttempts == nil {
		m.nativePromptAttempts = make(map[nativeDraftKey]*nativePromptAttempt)
	}
	m.nativePromptAttempts[key] = attempt
	m.nativeSending, m.nativePrompt = true, attempt
	m.exiting, m.deleting = false, false
	m.status = "sending…"
	return m.rerenderChrome(), m.admitNativePrompt(attempt)
}

func sameNativeFiles(left, right []pendingFile) bool {
	return slices.EqualFunc(left, right, func(a, b pendingFile) bool {
		return a.URL == b.URL && a.Filename == b.Filename
	})
}

func (m Model) admitNativePrompt(attempt *nativePromptAttempt) tea.Cmd {
	applied := attempt.draft
	applied.model, applied.agent = m.model, m.agent
	applied.pickModel, applied.pickAgent = m.nativeModelPicked, m.nativeAgentPicked
	return func() tea.Msg {
		result := nativePromptMsg{client: m.native, attempt: attempt, applied: applied}
		sessionID := attempt.session
		if sessionID == "" {
			input := openv2.SessionCreate{ID: "ses_" + attempt.id[4:]}
			if m.cfg.Directory != "" {
				input.Location = &openv2.LocationReference{Directory: m.cfg.Directory}
			}
			row, err := m.native.CreateSession(m.ctx, input)
			if err != nil {
				result.err = err
				return result
			}
			created := nativeSession(row)
			result.created, sessionID = &created, created.ID
		}
		if err := m.applyNativeSelections(sessionID); err != nil {
			result.err = err
			return result
		}
		input := openv2.Prompt{ID: attempt.id, Text: attempt.text, Files: slices.Clone(attempt.mentions)}
		for _, attachment := range attempt.draft.files {
			input.Files = append(input.Files, openv2.PromptFile{URI: attachment.URL, Name: attachment.Filename})
		}
		result.admitted, result.err = m.native.AdmitPrompt(m.ctx, sessionID, input)
		return result
	}
}

func (m Model) applyNativeSelections(session string) error {
	if m.model.ok() && m.nativeModelPicked {
		model := openv2.Model{ProviderID: m.model.Provider, ID: m.model.Model, Variant: m.model.effectiveVariant()}
		if err := m.native.SelectModel(m.ctx, session, model); err != nil {
			return err
		}
	}
	if m.agent != "" && m.nativeAgentPicked {
		return m.native.SelectAgent(m.ctx, session, m.agent)
	}
	return nil
}

func (m Model) nativePromptResult(msg nativePromptMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.attempt != m.nativePrompt {
		return m, nil
	}
	m.nativeSending = false
	m.nativePrompt = nil
	if msg.err != nil {
		if msg.attempt.key != m.nativeDraftKey(m.cfg.SessionID) {
			return m, nil
		}
		return m.showNativeError("prompt failed: " + msg.err.Error())
	}
	delete(m.nativePromptAttempts, msg.attempt.key)
	m = m.acknowledgeNativeDraft(msg.attempt.key, msg.applied, true)
	if msg.created != nil {
		m.store.sessions = upsertSession(m.store.sessions, *msg.created)
	}
	sessionID := msg.admitted.SessionID
	var sync tea.Cmd
	if m.nativeDraftKey(m.cfg.SessionID) == msg.attempt.key {
		m.cfg.SessionID, m.screen = sessionID, ScreenSession
		m.view.bgPulse = false
		m = m.resizeComposer()
		if m.clientCLI.Session.SubmitScroll != "keep" {
			m.scroll.ToTail()
		}
		sync = m.syncNativeSession()
	}
	user := openv2.Message{ID: msg.admitted.ID, Type: "user", Text: msg.attempt.text, Agent: msg.applied.agent}
	user.Time.Created = msg.admitted.Time.Created
	m.store = m.store.ingestHistory(sessionID, []wireWithParts{nativeMessage(sessionID, user)})
	m.store.version++
	m.status = "V2 · " + m.serverVersion
	m = m.pushHistory(msg.attempt.text)
	m.persist()
	return m.rerenderFull(), sync
}
