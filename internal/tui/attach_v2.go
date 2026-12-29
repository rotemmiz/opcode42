package tui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

// NewV2 builds the native-only transport for the executable. The connection
// picker and Restore can bind a saved URL through the same path.
func NewV2(cfg Config) Model {
	endpoint := cfg.URL
	cfg.URL = ""
	m := newModel(cfg, true)
	if endpoint != "" {
		m = m.configureNativeURL(endpoint)
	}
	return m
}

// configureNativeURL is used before the program starts and has no active PTY.
func (m Model) configureNativeURL(endpoint string) Model {
	next, _, err := m.bindNativeURL(endpoint)
	if err != nil {
		next.cfg.URL = endpoint
		next.cfg.Password = ""
		next = next.openConnectModal()
		next.conn, next.err, next.status = ConnError, err, err.Error()
		next.connectError = err.Error()
	}
	return next
}

func (m Model) bindNativeURL(endpoint string) (Model, tea.Cmd, error) {
	endpoint = strings.TrimSpace(endpoint)
	password := m.cfg.Password
	switching := m.native != nil && m.cfg.URL != endpoint
	if switching {
		password = ""
	}
	client, err := openv2.New(endpoint, openv2.Options{Password: password})
	if err != nil {
		return m, nil, err
	}
	cleanup := m.closePTY()
	if m.cancel != nil {
		m.cancel()
	}
	if m.nativeStream != nil {
		_ = m.nativeStream.Close()
		m.nativeStream = nil
	}
	if switching {
		m.cfg.SessionID, m.cfg.Prompt = "", ""
		m.cfg.Continue, m.cfg.Fork = false, false
		m.startupPromptArmed = false
		m.input.Reset()
		m.pendingFiles = nil
		m.pasteParts = nil
		m.nativeMentions = nil
		m.sessionDrafts = nil
		m.nativeDrafts = nil
		m.nativePromptAttempts = nil
		m.ac = autocomplete{}
		m.shellMode = false
		m.model = promptModel{}
		m.agent = ""
		m.cfg.Provider, m.cfg.Model, m.cfg.Agent = "", "", ""
		m.cfg.Directory = ""
		m.choices, m.agents = nil, nil
		m.mcpServers, m.skills = nil, nil
		m.store = newStore()
		m.screen = ScreenSplash
	}
	m.commands, m.commandCatalog = nil, nil
	m.nativePrompt, m.nativeSending = nil, false
	m.nativeActive, m.nativeActiveRevision = nil, 0
	m.nativeModelPicked, m.nativeAgentPicked = false, false
	m.nativePermissionRevision, m.nativeFormRevision = 0, 0
	m.nativeForms, m.nativeForm = nil, nativeFormEditor{}
	m.nativePersistentPTYAvailable = false
	m.nativePersistentPTYResume = persistentPTYResume{}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.native, m.cfg.URL, m.cfg.Password = client, endpoint, password
	m.serverVersion, m.nativeHistoryCursor, m.nativeSessionsCursor = "", "", ""
	m.revertMessageID = ""
	m.conn, m.err, m.status, m.attempt = Connecting, nil, "connecting to "+endpoint, 0
	m.eventCount = 0
	return m, cleanup, nil
}

type nativeStartupMsg struct {
	client  *openv2.Client
	startup nativeStartup
	err     error
}

type nativeHistoryMsg struct {
	client    *openv2.Client
	session   string
	cursor    string
	items     []wireWithParts
	requested string
	epoch     uint64
	err       error
}

type nativeSessionsMsg struct {
	client    *openv2.Client
	directory string
	asked     string
	page      openv2.Page[openv2.Session]
	err       error
	refresh   bool
}

func (m Model) loadNativeSessions() tea.Cmd {
	return func() tea.Msg {
		page, err := m.native.Sessions(m.ctx, openv2.SessionFilter{Cursor: m.nativeSessionsCursor})
		return nativeSessionsMsg{client: m.native, directory: m.cfg.Directory, asked: m.nativeSessionsCursor, page: page, err: err}
	}
}

func (m Model) nativeSessionsResult(msg nativeSessionsMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.directory != m.cfg.Directory || (!msg.refresh && msg.asked != m.nativeSessionsCursor) {
		return m, nil
	}
	if msg.err != nil {
		m.status = msg.err.Error()
		return m.rerenderChrome(), nil
	}
	m.nativeSessionsCursor = msg.page.Cursor.Next
	if len(msg.page.Data) == 0 || m.nativeSessionsCursor == msg.asked {
		m.nativeSessionsCursor = ""
	}
	for _, session := range msg.page.Data {
		m.store.sessions = upsertSession(m.store.sessions, nativeSession(session))
	}
	m.store.version++
	m = m.ensureModalListVisible()
	return m.rerenderFull(), nil
}

type nativeStreamMsg struct {
	client *openv2.Client
	stream *openv2.EventStream
	err    error
}

type nativeReconnectMsg struct {
	client *openv2.Client
}

type nativeActiveMsg struct {
	client   *openv2.Client
	revision uint64
	active   map[string]openv2.ActiveSession
	err      error
}

func (m Model) requestNativeActive() tea.Cmd {
	return func() tea.Msg {
		active, err := m.native.ActiveSessions(m.ctx)
		return nativeActiveMsg{m.native, m.nativeActiveRevision, active, err}
	}
}

func (m Model) nativeSessionBusy() bool {
	_, active := m.nativeActive[m.cfg.SessionID]
	return active
}

type nativeFrameMsg struct {
	stream *openv2.EventStream
	frame  openv2.Event
	err    error
}

func readNativeStartupCmd(ctx context.Context, client *openv2.Client, cfg Config) tea.Cmd {
	return func() tea.Msg {
		startup, err := readNativeStartup(ctx, client, cfg)
		return nativeStartupMsg{client: client, startup: startup, err: err}
	}
}

func (m Model) loadNativeHistory(session, cursor string) tea.Cmd {
	if m.native == nil || session == "" {
		return nil
	}
	return func() tea.Msg {
		items, next, err := readNativeHistory(m.ctx, m.native, session, cursor)
		return nativeHistoryMsg{client: m.native, session: session, items: items, cursor: next,
			requested: cursor, epoch: m.nativeHistoryEpoch, err: err}
	}
}

func openNativeStreamCmd(ctx context.Context, client *openv2.Client) tea.Cmd {
	return func() tea.Msg {
		stream, err := client.Events(ctx)
		if err == nil {
			first, receiveErr := stream.Recv()
			if receiveErr != nil {
				err = receiveErr
			} else if first.Type != "server.connected" {
				err = openv2.ErrProtocol
			}
			if err != nil {
				_ = stream.Close()
				stream = nil
			}
		}
		return nativeStreamMsg{client: client, stream: stream, err: err}
	}
}

func readNativeFrameCmd(stream *openv2.EventStream) tea.Cmd {
	return func() tea.Msg {
		frame, err := stream.Recv()
		return nativeFrameMsg{stream: stream, frame: frame, err: err}
	}
}

func (m Model) nativeStartupResult(msg nativeStartupMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native {
		return m, nil
	}
	if msg.err != nil {
		m.conn, m.err, m.status = ConnError, msg.err, msg.err.Error()
		if nativeUnauthorized(msg.err) {
			m.status = "Check the OpenCode server password"
			return m.promptNativePassword()
		} else if errors.Is(msg.err, openv2.ErrProtocol) {
			m.status = "This endpoint requires OpenCode V2"
		}
		return m.rerenderFull(), nil
	}
	m.nativeVerifiedURL = m.cfg.URL
	m.persistServerURL(m.nativeVerifiedURL)
	m.serverVersion = msg.startup.server.Version
	m.nativePersistentPTYAvailable = msg.startup.server.Capabilities != nil && msg.startup.server.Capabilities.PersistentPTY
	m.cfg.Directory = msg.startup.location.Directory
	m.nativeModelPicked = (m.cfg.Provider != "" && m.cfg.Model != "") || (msg.startup.selected == nil && m.model.ok())
	m.nativeAgentPicked = m.cfg.Agent != ""
	m.nativeSessionsCursor = msg.startup.nextSessions
	m.status = "V2 · " + m.serverVersion
	for _, session := range msg.startup.sessions {
		m.store.sessions = upsertSession(m.store.sessions, session)
	}
	if selected := msg.startup.selected; selected != nil {
		m.cfg.SessionID, m.screen = selected.ID, ScreenSession
		m = m.applyNativeSessionState(*selected)
		m.view.bgPulse = false
	}
	m.cfg.Continue, m.cfg.Fork = false, false
	m.store.version++
	return m.rerenderFull(), tea.Batch(openNativeStreamCmd(m.ctx, m.native), m.loadNativeHistory(m.cfg.SessionID, ""),
		m.requestNativeChildren(), m.requestModels(), m.requestAgents())
}

func (m Model) nativeHistoryResult(msg nativeHistoryMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.session != m.cfg.SessionID || msg.epoch != m.nativeHistoryEpoch {
		return m, nil
	}
	if msg.err != nil {
		if msg.requested != "" {
			m.nativeHistoryCursor = msg.requested
		}
		return m.showNativeError("history: " + msg.err.Error())
	}
	if msg.requested != "" || m.nativeHistoryCursor == "" {
		m.nativeHistoryCursor = msg.cursor
	}
	m.store = m.store.ingestNativePage(msg.session, msg.items, msg.requested != "")
	m.store.version++
	if msg.requested == "" {
		return m.rerenderNativeTranscript(), nil
	}
	return m.rerenderFull(), nil
}

func (m Model) nativeStreamResult(msg nativeStreamMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || m.nativeStream != nil {
		if msg.stream != nil {
			_ = msg.stream.Close()
		}
		return m, nil
	}
	if msg.err != nil {
		if nativeUnauthorized(msg.err) {
			m.conn, m.err, m.status = ConnError, msg.err, "Check the OpenCode server password"
			return m.promptNativePassword()
		}
		return m.nativeReconnect()
	}
	reconnecting := m.conn == Reconnecting
	m.nativeStream = msg.stream
	m.conn, m.attempt = Connected, 0
	m.status = "V2 · " + m.serverVersion
	m, catalog := m.invalidateNativeCommands()
	commands := []tea.Cmd{readNativeFrameCmd(msg.stream), m.requestNativeActive(), m.requestMCP(), catalog}
	if reconnecting {
		commands = append(commands, m.syncNativeSession())
	} else {
		commands = append(commands, m.requestNativePermissions(), m.requestNativeForms())
	}
	if m.startupPromptArmed {
		m.startupPromptArmed = false
		next, submit := m.submit()
		return next, tea.Batch(append(commands, submit)...)
	}
	return m.rerenderChrome(), tea.Batch(commands...)
}

func nativeUnauthorized(err error) bool {
	var response *openv2.HTTPError
	return errors.As(err, &response) && response.StatusCode == http.StatusUnauthorized
}

func (m Model) nativeFrameResult(msg nativeFrameMsg) (tea.Model, tea.Cmd) {
	if msg.stream != m.nativeStream {
		return m, nil
	}
	if msg.err != nil {
		_ = msg.stream.Close()
		m.nativeStream = nil
		return m.nativeReconnect()
	}
	m.eventCount++
	catalogChanged := msg.frame.Type == "command.updated" || msg.frame.Type == "plugin.updated" ||
		msg.frame.Type == "config.updated"
	if catalogChanged || msg.frame.Type == "mcp.status.changed" || strings.HasPrefix(msg.frame.Type, "tui.") {
		command := readNativeFrameCmd(msg.stream)
		if location := msg.frame.Location; location != nil && (location.WorkspaceID != "" || location.Directory != m.promptDirectory()) {
			return m, command
		}
		if msg.frame.Type == "mcp.status.changed" {
			return m, tea.Batch(command, m.requestMCP())
		}
		if catalogChanged {
			next, refresh := m.invalidateNativeCommands()
			return next, tea.Batch(command, refresh)
		}
		next, action, _ := m.handleTUIControlEvent(msg.frame.Type, msg.frame.Data)
		return next, tea.Batch(command, action)
	}
	if msg.frame.Type == "permission.asked" || msg.frame.Type == "permission.replied" {
		next, reply := m.nativePermissionFrame(msg.frame)
		return next, tea.Batch(readNativeFrameCmd(msg.stream), reply)
	}
	if strings.HasPrefix(msg.frame.Type, "form.") {
		return m.nativeFormFrame(msg.frame), readNativeFrameCmd(msg.stream)
	}
	if strings.HasPrefix(msg.frame.Type, "session.revert.") {
		next, refresh := m.nativeRevertFrame(msg.frame)
		return next, tea.Batch(readNativeFrameCmd(msg.stream), refresh)
	}
	if msg.frame.Type == "session.created" {
		return m.nativeSessionCreatedFrame(msg.frame), readNativeFrameCmd(msg.stream)
	}
	if msg.frame.Type == "session.model.selected" || msg.frame.Type == "session.agent.selected" {
		return m.nativeSelectionFrame(msg.frame), readNativeFrameCmd(msg.stream)
	}
	var owner struct {
		SessionID string `json:"sessionID"`
	}
	command := readNativeFrameCmd(msg.stream)
	if json.Unmarshal(msg.frame.Data, &owner) != nil || owner.SessionID == "" {
		return m, command
	}
	switch msg.frame.Type {
	case "session.execution.started", "session.shell.started":
		if m.nativeActive == nil {
			m.nativeActive = make(map[string]openv2.ActiveSession)
		}
		m.nativeActive[owner.SessionID] = openv2.ActiveSession{Type: "running"}
		m.nativeActiveRevision++
	case "session.execution.succeeded", "session.execution.interrupted", "session.execution.failed", "session.shell.ended":
		delete(m.nativeActive, owner.SessionID)
		m.nativeActiveRevision++
	}
	current := m.cfg.SessionID
	if current == "" && m.nativePrompt != nil {
		current = "ses_" + m.nativePrompt.id[4:]
	}
	if owner.SessionID != current {
		return m, command
	}
	version := m.store.version
	m.store = m.store.reduceNativeTranscript(current, msg.frame)
	if version != m.store.version {
		m = m.rerenderNativeTranscript()
	}
	switch msg.frame.Type {
	case "session.inbox.enqueued", "session.inbox.delivery.changed", "session.inbox.cancelled", "session.inbox.delivered":
		next, refresh := m.refreshNativeInbox()
		return next, tea.Batch(command, refresh)
	case "session.execution.started":
		return m.rerenderChrome(), command
	case "session.execution.succeeded", "session.execution.interrupted", "session.execution.failed", "session.shell.started", "session.shell.ended":
		return m.rerenderChrome(), tea.Batch(command, m.loadNativeHistory(current, ""))
	}
	return m, command
}

func (m Model) nativeReconnect() (tea.Model, tea.Cmd) {
	m.conn, m.status = Reconnecting, "reconnecting…"
	client := m.native
	cmd := tea.Tick(reconnectDelay(m.attempt), func(time.Time) tea.Msg {
		return nativeReconnectMsg{client: client}
	})
	m.attempt++
	return m.rerenderChrome(), cmd
}

func (m Model) nativeBuildBadge() string {
	if m.serverVersion == "" {
		return ""
	}
	badge := "V2 · " + m.serverVersion
	if m.conn == Reconnecting {
		badge += " · reconnecting…"
	}
	return badge
}

func (m Model) showNativeError(message string) (Model, tea.Cmd) {
	m.status = message
	cmd := m.pushToast(toastError, message)
	return m.rerenderChrome(), cmd
}
