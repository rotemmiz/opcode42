package tui

import (
	"crypto/rand"
	"errors"
	"net/http"
	"strings"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeRouteMsg struct {
	client    *openv2.Client
	epoch     uint64
	directory string
	inner     tea.Msg
}

func (m Model) ownNativeRoute(inner tea.Msg) nativeRouteMsg {
	return nativeRouteMsg{client: m.native, epoch: m.nativeHistoryEpoch, directory: m.cfg.Directory, inner: inner}
}

func (m Model) createSession() tea.Cmd {
	if m.native == nil || m.serverVersion == "" {
		return nil
	}
	return func() tea.Msg {
		created, err := m.native.CreateSession(m.ctx, openv2.SessionCreate{ID: "ses_" + rand.Text(),
			Location: &openv2.LocationReference{Directory: m.cfg.Directory}})
		return m.ownNativeRoute(sessionOpenedMsg{session: nativeSession(created), err: err})
	}
}

func (m Model) deleteSession(id string) tea.Cmd {
	if m.native == nil || id == "" {
		return nil
	}
	return func() tea.Msg {
		err := m.native.DeleteSession(m.ctx, id)
		return nativeLocationMsg{m.native, m.promptDirectory(), sessionDeletedMsg{id: id, err: err}}
	}
}

func (m Model) renameSession(id, title string) tea.Cmd {
	if m.native == nil || id == "" {
		return nil
	}
	return func() tea.Msg {
		err := m.native.UpdateSession(m.ctx, id, openv2.SessionUpdate{Title: &title})
		if err != nil {
			return m.ownNativeRoute(renamedMsg{err: err})
		}
		changed, err := m.native.Session(m.ctx, id)
		return m.ownNativeRoute(renamedMsg{session: nativeSession(changed), err: err})
	}
}

func (m Model) forkSession(id, before, prompt string) tea.Cmd {
	if m.native == nil || id == "" {
		return nil
	}
	return func() tea.Msg {
		branch, err := m.native.Fork(m.ctx, id, before)
		return m.ownNativeRoute(forkedMsg{session: nativeSession(branch), prompt: prompt, err: err})
	}
}

func (m Model) abortSession(id string) tea.Cmd {
	if m.native == nil || id == "" {
		return nil
	}
	return func() tea.Msg {
		_, err := m.native.Interrupt(m.ctx, id, false)
		return m.ownNativeRoute(abortedMsg{err: err})
	}
}

type nativeCommandMsg struct {
	client            *openv2.Client
	directory         string
	previous          string
	key               nativeDraftKey
	draft             nativeSessionDraft
	selectionsApplied bool
	shell             bool
	created           *Session
	uncertain         bool
	fallbackPrompt    bool
	err               error
}

func (m Model) nativeCommandStart() nativeCommandMsg {
	return nativeCommandMsg{client: m.native, directory: m.cfg.Directory, previous: m.cfg.SessionID,
		key: m.nativeDraftKey(m.cfg.SessionID), draft: m.snapshotNativeDraft()}
}

func (m Model) submitNativeShell(command string) (tea.Model, tea.Cmd) {
	if command == "" || len(m.pendingFiles) > 0 {
		m.status = "Shell mode requires a command without attachments"
		return m.rerenderChrome(), nil
	}
	m.nativeSending = true
	id := "msg_" + rand.Text()
	started := m.nativeCommandStart()
	started.shell = true
	return m.rerenderChrome(), func() tea.Msg {
		result := started
		session := result.previous
		if session == "" {
			created, err := m.native.CreateSession(m.ctx, openv2.SessionCreate{ID: "ses_" + id[4:],
				Location: &openv2.LocationReference{Directory: m.cfg.Directory}})
			if err != nil {
				result.err = err
				return result
			}
			row := nativeSession(created)
			result.created, session = &row, row.ID
		}
		result.err = m.native.RunShell(m.ctx, session, id, command)
		if nativeWriteUncertain(result.err) {
			row, err := m.native.Message(m.ctx, session, id)
			if err == nil && row.ID == id {
				result.err = nil
			} else {
				result.uncertain = true
			}
		}
		return result
	}
}

func (m Model) compactSession() (Model, tea.Cmd) {
	if m.native == nil || m.cfg.SessionID == "" {
		m.status = "Open a session to summarize its context"
		return m.rerenderChrome(), nil
	}
	m.status = "summarizing…"
	return m.rerenderChrome(), func() tea.Msg {
		_, err := m.native.Compact(m.ctx, m.cfg.SessionID, "msg_"+rand.Text(), openv2.Queue)
		return m.ownNativeRoute(summarizedMsg{err: err})
	}
}

func (m Model) submitNativeCommand(name, text string, fallbackPrompt bool) (tea.Model, tea.Cmd) {
	if m.native == nil || m.conn != Connected || m.nativeSending {
		return m, nil
	}
	m.nativeSending = true
	m.ac = autocomplete{}
	return m.rerenderChrome(), m.runNativeCommand(name, text, fallbackPrompt)
}

func (m Model) runNativeCommand(name, text string, fallbackPrompt bool) tea.Cmd {
	started := m.nativeCommandStart()
	started.fallbackPrompt = fallbackPrompt
	return func() tea.Msg {
		result := started
		id := result.previous
		if id == "" {
			created, err := m.native.CreateSession(m.ctx, openv2.SessionCreate{ID: "ses_" + rand.Text(),
				Location: &openv2.LocationReference{Directory: m.cfg.Directory}})
			if err != nil {
				result.err = err
				return result
			}
			converted := nativeSession(created)
			result.created, id = &converted, converted.ID
		}
		if result.err = m.applyNativeSelections(id); result.err != nil {
			return result
		}
		result.selectionsApplied = true
		var attachments []openv2.PromptFile
		if i := strings.IndexAny(result.draft.text, " \t"); i >= 0 {
			shifted := editNativeMentions(result.draft.mentions, result.draft.text, result.draft.text[i+1:])
			attachments = nativeMentionFiles(shifted, result.draft.text[i+1:], text)
		}
		for _, file := range result.draft.files {
			attachments = append(attachments, openv2.PromptFile{URI: file.URL, Name: file.Filename})
		}
		result.err = m.native.RunCommand(m.ctx, id, name, text, attachments)
		result.uncertain = nativeWriteUncertain(result.err)
		return result
	}
}

func (m Model) nativeCommandResult(msg nativeCommandMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native {
		return m, nil
	}
	m.nativeSending = false
	if msg.directory != m.cfg.Directory {
		return m, nil
	}
	current := m.nativeDraftKey(m.cfg.SessionID) == msg.key
	if msg.err == nil || msg.uncertain {
		if current && msg.shell && msg.draft.matches(m.nativeComposerContent()) {
			m.shellMode = false
			m.input.Placeholder = m.composerPlaceholder()
		}
		m = m.acknowledgeNativeDraft(msg.key, msg.draft, msg.selectionsApplied)
	}
	if msg.created != nil {
		m.store.sessions = upsertSession(m.store.sessions, *msg.created)
		m.store.version++
		if current {
			m.cfg.SessionID, m.screen = msg.created.ID, ScreenSession
			m.view.bgPulse = false
		}
	}
	if !current {
		return m.rerenderFull(), nil
	}
	// A typed slash name can reach the server while the palette is still loading.
	// Only an explicit command miss allows the same draft to be sent as a prompt.
	var failure *openv2.HTTPError
	if msg.fallbackPrompt && errors.As(msg.err, &failure) &&
		failure.StatusCode == http.StatusNotFound && failure.Kind == "CommandNotFoundError" &&
		msg.draft.matches(m.nativeComposerContent()) {
		return m.rerenderFull().submit()
	}
	if msg.err != nil {
		message := "command failed: " + msg.err.Error()
		if msg.uncertain {
			message = "Command may have run. Check the session before entering it again."
		}
		next, toast := m.showNativeError(message)
		return next.rerenderFull(), tea.Batch(toast, next.syncNativeSession())
	}
	return m.rerenderFull(), m.syncNativeSession()
}

func nativeWriteUncertain(err error) bool {
	if err == nil {
		return false
	}
	var response *openv2.HTTPError
	return !errors.As(err, &response) || response.StatusCode == http.StatusRequestTimeout || response.StatusCode >= 500
}
