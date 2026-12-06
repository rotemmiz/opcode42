package tui

import (
	"cmp"
	"context"
	"os"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/rotemmiz/opcode42/internal/mdns"
	"github.com/rotemmiz/opcode42/internal/tui/theme"
	opcode42client "github.com/rotemmiz/opcode42/sdk/go"
)

// modalKind is the active command overlay (none = the normal screen).
type modalKind int

const (
	modalNone modalKind = iota
	modalPalette
	modalSessions
	modalModels
	modalAgents
	modalThemes
	modalTimeline
	modalStatus
	modalRename  // text-input overlay (rename the current session)
	modalMCP     // read-only: configured MCP servers (GET /mcp)
	modalSkills  // read-only: available skills (GET /skill)
	modalHelp    // read-only: keybindings / commands reference
	modalVariant // model-variant picker (plan 08b §7)
	modalStash   // stashed prompt drafts (plan 08b §6)
	modalConnect // mDNS server picker + manual URL entry (plan 08e §D2)
	modalMessage // DialogMessage: revert/copy/fork a user turn (08f H9)
	modalStagedRevert
	modalConfirmRevert
	modalNativeProjects
	modalNativeWorktrees
	modalNativeInbox
	modalNativeInboxAction
	modalNativeAuth
	modalFork // DialogForkFromTimeline: full or anchored fork (08f H9)
)

// paletteAction identifies a command-palette entry (dispatched by id, not index,
// so the list order can change without remapping).
type paletteAction int

const (
	paNewSession paletteAction = iota
	paSwitchSession
	paSwitchModel
	paSwitchAgent
	paSwitchTheme
	paTimeline
	paStatus
	paRefresh
	paRename
	paShare
	paUnshare
	paSummarize
	paAbort
	paFork
	paDelete
	paDiff
	paTerminal
	paVariant
	paStash
	paStashList
	paMCP
	paSkills
	paHelp
	paDocs          // docs.open (08f H8 / G.1)
	paConnect       // open the connect overlay (plan 08e §D2)
	paUndo          // messages_undo (08f H1b)
	paRedo          // messages_redo (08f H1b)
	paTerminalTitle // terminal.title.toggle (08f H6)
	paToggleOsc52   // clipboard.osc52.toggle (08f H11 / plan G.13)
	paToggleMouse   // terminal text selection (disables mouse capture; 08f G.2/G.14)

	// Display toggles (08f H7 / plan G.11 — opencode app.toggle.*).
	paToggleAnimations       // app.toggle.animations
	paToggleFileContext      // app.toggle.file_context (no render consumer yet)
	paToggleDiffTree         // closest Opcode42 surface to app.toggle.diffwrap (reuses diffTreeHidden)
	paTogglePasteSummary     // app.toggle.paste_summary
	paToggleSessionDirFilter // app.toggle.session_directory_filter (no render consumer yet)

	// Theme mode + lock (08f H7 / plan G.12).
	paThemeSwitchMode // theme.switch_mode
	paThemeModeLock   // theme.mode.lock
	paNativeWorkspaces
	paNativeInbox
)

type paletteCmd struct {
	label  string
	action paletteAction
}

// paletteItems are the command-palette entries, in display order.
var paletteItems = []paletteCmd{
	{"New session", paNewSession},
	{"Switch session", paSwitchSession},
	{"Switch model", paSwitchModel},
	{"Model variant", paVariant},
	{"Switch agent", paSwitchAgent},
	{"Switch theme", paSwitchTheme},
	{"Timeline", paTimeline},
	{"Undo last turn", paUndo},
	{"Redo (unrevert)", paRedo},
	{"Status", paStatus},
	{"Rename session", paRename},
	{"Fork session", paFork},
	{"Summarize context", paSummarize},
	{"Interrupt (abort turn)", paAbort},
	{"Review changes (diff)", paDiff},
	{"Terminal (PTY)", paTerminal},
	{"Stash draft", paStash},
	{"Stashed drafts", paStashList},
	{"Share session", paShare},
	{"Unshare session", paUnshare},
	{"Delete session", paDelete},
	{"MCP servers", paMCP},
	{"Skills", paSkills},
	{"Connect to daemon", paConnect},
	{"Keybindings / help", paHelp},
	{"Open docs", paDocs},
	{"Refresh sessions", paRefresh},
	{"Toggle terminal title", paTerminalTitle},
	{"Toggle OSC 52 clipboard", paToggleOsc52},        // label resolved dynamically — paletteLabel
	{"Enable terminal text selection", paToggleMouse}, // label resolved dynamically — paletteLabel
	{"Disable animations", paToggleAnimations},        // label resolved dynamically — paletteLabel
	{"Disable file context", paToggleFileContext},     // label resolved dynamically — paletteLabel
	{"Toggle diff file tree", paToggleDiffTree},
	{"Disable paste summary", paTogglePasteSummary},                   // label resolved dynamically — paletteLabel
	{"Disable session directory filtering", paToggleSessionDirFilter}, // label resolved dynamically — paletteLabel
	{"Switch to light mode", paThemeSwitchMode},                       // label resolved dynamically — paletteLabel
	{"Lock theme mode", paThemeModeLock},                              // label resolved dynamically — paletteLabel
}

// paletteLabel resolves a palette entry's display label, substituting live
// on/off or mode text for entries whose title reflects current state —
// mirrors opencode's dynamic command titles (app.tsx: kv.get(...) ? "Disable
// …" : "Enable …"). Entries not listed here just use their static label.
func (m Model) paletteLabel(it paletteCmd) string {
	switch it.action {
	case paToggleOsc52:
		if m.osc52Enabled {
			return "Disable OSC 52 clipboard"
		}
		return "Enable OSC 52 clipboard"
	case paToggleMouse:
		// mouseDisabled → native terminal drag-select works (plan 08f G.2
		// known divergence: Bubble Tea has no in-app selection model).
		if m.mouseDisabled {
			return "Disable terminal text selection"
		}
		return "Enable terminal text selection"
	case paToggleAnimations:
		if m.noAnim {
			return "Enable animations"
		}
		return "Disable animations"
	case paToggleFileContext:
		if m.fileContextEnabled {
			return "Disable file context"
		}
		return "Enable file context"
	case paTogglePasteSummary:
		if m.pasteSummaryEnabled {
			return "Disable paste summary"
		}
		return "Enable paste summary"
	case paToggleSessionDirFilter:
		if m.sessionDirFilterEnabled {
			return "Disable session directory filtering"
		}
		return "Enable session directory filtering"
	case paThemeSwitchMode:
		if m.termDark {
			return "Switch to light mode"
		}
		return "Switch to dark mode"
	case paThemeModeLock:
		if m.themeModeLocked {
			return "Unlock theme mode"
		}
		return "Lock theme mode"
	default:
		return it.label
	}
}

// Modal action results.
type (
	sessionOpenedMsg struct {
		session Session
		err     error
	}
	sessionDeletedMsg struct {
		id  string
		err error
	}
)

// newSessionCmd creates a session and opens it (no prompt).
func newSessionCmd(ctx context.Context, c *opcode42client.Opcode42Client) tea.Cmd {
	return func() tea.Msg {
		var ss Session
		err := c.PostJSON(ctx, "/session", map[string]any{}, &ss)
		return sessionOpenedMsg{session: ss, err: err}
	}
}

// deleteSessionCmd deletes a session by id.
func deleteSessionCmd(ctx context.Context, c *opcode42client.Opcode42Client, id string) tea.Cmd {
	return func() tea.Msg {
		return sessionDeletedMsg{id: id, err: c.Delete(ctx, "/session/"+id)}
	}
}

// orderedSessions returns the sessions newest-first (the store keeps them
// ascending by id; descending id == newest-first).
func (m Model) orderedSessions() []Session {
	out := make([]Session, len(m.store.sessions))
	for i, s := range m.store.sessions {
		out[len(out)-1-i] = s
	}
	if m.nativeMode {
		slices.SortStableFunc(out, func(a, b Session) int { return cmp.Compare(b.native.updated, a.native.updated) })
	}
	return out
}

// sessionSubtreeRows renders the sessions list as a parent→children subtree
// (plan 08e §C4): top-level (parentID == "") sessions newest-first, each
// followed by its children indented with a ├─/└─ prefix. Unlike the flat
// list (which filters out children), the subtree view shows them — matching
// Android's D1 rail. Returns the row labels in display order; the
// corresponding session IDs are available via sessionSubtreeIDs so
// modalSelect can resolve the highlighted row.
func (m Model) sessionSubtreeRows() []string {
	var rows []string
	for _, s := range m.orderedSessions() {
		if s.ParentID != "" {
			continue
		}
		rows = append(rows, sessionRowLabel(s))
		kids := m.childrenOf(s.ID)
		for i, kid := range kids {
			prefix := "├─ "
			if i == len(kids)-1 {
				prefix = "└─ "
			}
			rows = append(rows, prefix+sessionRowLabel(kid))
		}
	}
	return rows
}

// sessionSubtreeIDs returns the session IDs in the same display order as
// sessionSubtreeRows, so modalSelect can resolve the highlighted row to a
// session id. Children are included (the subtree view doesn't filter them,
// unlike the flat main list).
func (m Model) sessionSubtreeIDs() []string {
	var ids []string
	for _, s := range m.orderedSessions() {
		if s.ParentID != "" {
			continue
		}
		ids = append(ids, s.ID)
		for _, kid := range m.childrenOf(s.ID) {
			ids = append(ids, kid.ID)
		}
	}
	return ids
}

// sessionIDAtModalSel resolves the modal selection to a session id, handling
// both the flat list (orderedSessions) and the subtree view
// (sessionSubtreeIDs). Returns "" when the selection is out of range.
func (m Model) sessionIDAtModalSel() string {
	if m.view.sessionsSubtree {
		ids := m.sessionSubtreeIDs()
		if m.modalSel < len(ids) {
			return ids[m.modalSel]
		}
		return ""
	}
	ss := m.orderedSessions()
	if m.modalSel < len(ss) {
		return ss[m.modalSel].ID
	}
	return ""
}

// modalItems returns the visible rows + an optional footer hint for the modal.
func (m Model) modalItems() (title string, rows []string, footer string) {
	switch m.modal {
	case modalPalette:
		for _, it := range m.paletteChoices() {
			rows = append(rows, m.paletteLabel(it))
		}
		if len(rows) == 0 {
			rows = []string{"No matching commands"}
		}
		return "Commands", rows, "↑↓ move · enter select · esc close"
	case modalSessions:
		if m.view.sessionsSubtree {
			rows = m.sessionSubtreeRows()
		} else {
			for _, s := range m.orderedSessions() {
				rows = append(rows, sessionRowLabel(s))
			}
		}
		if m.nativeSessionsCursor != "" && !m.view.sessionsSubtree {
			rows = append(rows, "Load older sessions")
		}
		if len(rows) == 0 {
			rows = []string{"(no sessions — ctrl+n to create)"}
		}
		return "Sessions", rows, "enter open · ctrl+n new · ctrl+d delete · t subtree · esc close"
	case modalNativeProjects, modalNativeWorktrees:
		return m.nativeWorkspaceItems()
	case modalNativeInbox, modalNativeInboxAction:
		return m.nativeInboxItems()
	case modalModels:
		for _, ch := range m.choices {
			mark := "  "
			if ch.Provider == m.model.Provider && ch.Model == m.model.Model {
				mark = "● " // the active model
			}
			rows = append(rows, mark+ch.label())
		}
		if len(rows) == 0 {
			rows = []string{"(no connected providers — set a provider API key)"}
		}
		return "Models", rows, "enter select · esc close"
	case modalAgents:
		for _, a := range m.agents {
			mark := "  "
			if a.name == m.agent {
				mark = "● " // the active agent
			}
			row := mark + a.name
			if a.mode != "" {
				row += "  " + a.mode
			}
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			rows = []string{"(no agents)"}
		}
		return "Agents", rows, "enter select · esc close"
	case modalThemes:
		for _, n := range theme.Palettes() {
			mark := "  "
			if n.Name == m.themeName {
				mark = "● " // the active theme
			}
			rows = append(rows, mark+n.Name)
		}
		return "Themes", rows, "enter select · esc close"
	case modalTimeline:
		for _, it := range m.timelineItems() {
			rows = append(rows, truncate(it.title, 52))
		}
		if m.nativeMode && m.revertMessageID != "" {
			rows = append(rows, "Review staged revert")
		}
		if len(rows) == 0 {
			rows = []string{"(no turns yet)"}
		}
		return "Timeline", rows, "enter message actions · esc close"
	case modalStagedRevert:
		return "Staged revert", []string{"Clear revert", "Commit revert"}, "enter select · esc close"
	case modalConfirmRevert:
		return "Commit staged revert", []string{"Keep staged", "Commit and discard later turns"}, "enter select · esc close"
	case modalMessage:
		rows = []string{
			"Revert  undo messages and file changes",
			"Copy  message text to clipboard",
			"Fork  create a new session",
		}
		if m.nativeMode {
			rows[0] = "Stage revert"
			rows = append(rows, "View turn changes")
		}
		return "Message Actions", rows, "enter select · esc close"
	case modalFork:
		rows = append(rows, "Full session")
		items := m.timelineItems()
		for i := len(items) - 1; i >= 0; i-- {
			rows = append(rows, truncate(items[i].title, 52))
		}
		return "Fork session", rows, "enter fork · esc close"
	case modalStatus:
		for _, line := range m.statusLines() {
			rows = append(rows, truncate(line, 52)) // keep within the panel
		}
		return "Status", rows, "esc close"
	case modalMCP:
		for _, s := range m.mcpServers {
			row := s.Name
			if s.Status != "" {
				row += "  " + s.Status
			}
			rows = append(rows, truncate(row, 52))
		}
		if len(rows) == 0 {
			rows = []string{"(no MCP servers)"}
		}
		return "MCP servers", rows, "esc close"
	case modalSkills:
		for _, s := range m.skills {
			row := s.Name
			if s.Description != "" {
				row += "  " + s.Description
			}
			rows = append(rows, truncate(row, 52))
		}
		if len(rows) == 0 {
			rows = []string{"(no skills)"}
		}
		return "Skills", rows, "esc close"
	case modalHelp:
		rows = helpRows()
		if m.nativeMode {
			rows = append(rows, "  ctrl+x W     choose a project or worktree")
		}
		return "Keybindings", rows, "esc close"
	case modalVariant:
		for _, v := range m.activeVariants() {
			mark := "  "
			if v == m.model.Variant {
				mark = "● " // the active variant
			}
			rows = append(rows, mark+v)
		}
		if len(rows) == 0 {
			rows = []string{"(this model has no variants)"}
		}
		return "Model variant", rows, "enter select · esc close"
	case modalStash:
		for _, d := range m.stash {
			rows = append(rows, truncate(firstLine(d), 52))
		}
		if len(rows) == 0 {
			rows = []string{"(no stashed drafts)"}
		}
		return "Stashed drafts", rows, "enter restore · ctrl+d delete · esc close"
	case modalConnect:
		// Nearby-servers list populated by D1's mDNS browser. The manual URL
		// field is rendered above the list by modalView's modalConnect branch
		// (the overlay has its own layout — a text input + a list — instead of
		// the plain rows+footer shape). modalItems only carries the selectable
		// server rows here; modalView reads them via this case too.
		for _, svc := range m.discoveredServers {
			rows = append(rows, m.connectRowLabel(svc))
		}
		if len(rows) == 0 {
			rows = []string{"(no nearby daemons — enter a URL above)"}
		}
		return "Connect", rows, "↑↓ move · enter connect · tab edit URL · esc close"
	default:
		return "", nil, ""
	}
}

func sessionRowLabel(s Session) string {
	if s.Title != "" {
		return s.Title
	}
	return s.ID
}

// connectRowLabel renders one nearby-daemon row: a colored reachability dot,
// the instance name, and host:port. The dot is best-effort: green ● means a
// recent /global/health probe succeeded, amber ● means unknown/unreachable.
// The probe state lives on m.serverProbe (keyed by host:port); a missing entry
// reads as "unknown" (amber) — the probe is async and may still be in flight.
func (m Model) connectRowLabel(svc mdns.DiscoveredService) string {
	dotColor := m.styles.P.Amber // unknown / unreachable
	if p, ok := m.serverProbe[connectProbeKey(svc)]; ok && p.reachable {
		dotColor = m.styles.P.Green
	}
	dot := lipgloss.NewStyle().Foreground(dotColor).Render("●")
	return dot + "  " + svc.Name + "  " + svc.Host + ":" + strconv.Itoa(svc.Port)
}

// connectProbeKey is the dedupe key for reachability probes (host:port).
func connectProbeKey(svc mdns.DiscoveredService) string {
	return svc.Host + ":" + strconv.Itoa(svc.Port)
}

// modalCount is the number of selectable rows in the active modal.
func (m Model) modalCount() int {
	_, rows, _ := m.modalItems()
	return len(rows)
}

// modalListMaxRows is the visible row budget for windowed list modals
// (buildModalPanel). Help is unwindowed.
func (m Model) modalListMaxRows() int {
	if m.modal == modalHelp {
		return m.modalCount()
	}
	if m.modal == modalConnect {
		return 10
	}
	return 12
}

// ensureModalListVisible scrolls modalListOff so modalSel stays inside the
// sticky window. Used by keyboard nav only — mouse hover must not call this
// (hover only highlights rows already on screen).
func (m Model) ensureModalListVisible() Model {
	maxRows := m.modalListMaxRows()
	n := m.modalCount()
	if m.modal == modalConnect {
		n = len(m.discoveredServers)
	}
	if n <= maxRows {
		m.modalListOff = 0
		return m
	}
	if m.modalSel < m.modalListOff {
		m.modalListOff = m.modalSel
	}
	if m.modalSel >= m.modalListOff+maxRows {
		m.modalListOff = m.modalSel - maxRows + 1
	}
	if hi := n - maxRows; m.modalListOff > hi {
		m.modalListOff = hi
	}
	if m.modalListOff < 0 {
		m.modalListOff = 0
	}
	return m
}

// openModal opens a list modal at sel and resets the sticky list window.
func (m Model) openModal(kind modalKind, sel int) Model {
	m.modal, m.modalSel, m.modalListOff = kind, sel, 0
	if kind == modalPalette {
		m.paletteQuery = ""
	}
	return m.ensureModalListVisible()
}

// modalSelect dispatches the highlighted row.
func (m Model) modalSelect() (tea.Model, tea.Cmd) {
	switch m.modal {
	case modalNativeProjects, modalNativeWorktrees:
		return m.selectNativeWorkspace()
	case modalNativeInbox, modalNativeInboxAction:
		return m.selectNativeInbox()
	case modalPalette:
		choices := m.paletteChoices()
		if m.modalSel >= len(choices) {
			return m, nil
		}
		m.modal = modalNone
		switch choices[m.modalSel].action {
		case paNativeWorkspaces:
			return m.openNativeWorkspacePicker()
		case paNativeInbox:
			return m.openNativeInbox()
		case paNewSession:
			return m, m.createSession()
		case paSwitchSession:
			m = m.openModal(modalSessions, 0)
			if m.nativeMode {
				return m, nil
			}
			return m, loadSessionsCmd(m.ctx, m.client)
		case paSwitchModel: // open pre-highlighted on the active model, refresh
			m = m.openModal(modalModels, m.modelSelIndex())
			return m, m.requestModels()
		case paSwitchAgent:
			m = m.openModal(modalAgents, m.agentSelIndex())
			return m, m.requestAgents()
		case paSwitchTheme:
			m = m.openModal(modalThemes, m.themeSelIndex())
			return m, nil
		case paTimeline:
			m = m.openModal(modalTimeline, 0)
			return m, nil
		case paUndo:
			return m.undoLastTurn()
		case paRedo:
			return m.redoTurn()
		case paStatus:
			m = m.openModal(modalStatus, 0)
			return m, nil
		case paRename:
			return m.openRename()
		case paShare:
			return m.shareOrCopyLink()
		case paUnshare:
			return m.unshareCurrent()
		case paSummarize:
			return m.compactSession()
		case paAbort:
			if m.cfg.SessionID == "" {
				return m, nil
			}
			m.status = "interrupting…"
			return m, m.abortSession(m.cfg.SessionID)
		case paFork:
			if m.cfg.SessionID == "" {
				return m, nil
			}
			// DialogForkFromTimeline (plan 08f H9) — pick full session or
			// an anchored user turn instead of forking immediately.
			m = m.openModal(modalFork, 0)
			return m, nil
		case paDelete:
			if m.cfg.SessionID == "" {
				return m, nil
			}
			return m, m.deleteSession(m.cfg.SessionID)
		case paDiff:
			return m.openDiff()
		case paTerminal:
			return m.focusOrOpenPTY()
		case paVariant:
			m = m.openModal(modalVariant, m.variantSelIndex())
			return m, nil
		case paStash:
			return m.stashDraft(), nil
		case paStashList:
			m = m.openModal(modalStash, 0)
			return m, nil
		case paMCP:
			m = m.openModal(modalMCP, 0)
			return m, m.requestMCP()
		case paSkills:
			m = m.openModal(modalSkills, 0)
			return m, m.requestSkills()
		case paConnect:
			m = m.openConnectModal()
			if m.discoverCtx != nil {
				return m, startDiscoverCmd(m.discoverCtx)
			}
			return m, nil
		case paHelp:
			m = m.openModal(modalHelp, 0)
			return m, nil
		case paDocs:
			return m, openDocsCmd()
		case paRefresh:
			if m.nativeMode {
				return m, m.refreshNativeSessions()
			}
			return m, loadSessionsCmd(m.ctx, m.client)
		case paTerminalTitle:
			// terminal.title.toggle (plan 08f H6).
			m.terminalTitleEnabled = !m.terminalTitleEnabled
			if m.terminalTitleEnabled {
				m.status = "terminal title: on"
			} else {
				m.status = "terminal title: off"
			}
			m.persist()
			m = m.rerenderChrome()
			return m, nil
		case paToggleOsc52:
			// clipboard.osc52.toggle (plan 08f H11 / G.13). --no-osc52
			// forces off — the palette entry is a no-op then, mirroring
			// paToggleAnimations / --no-anim.
			if m.cfg.NoOSC52 {
				m.status = "OSC 52 clipboard forced off (--no-osc52)"
				return m, nil
			}
			m.osc52Enabled = !m.osc52Enabled
			if m.osc52Enabled {
				m.status = "OSC 52 clipboard: on"
			} else {
				m.status = "OSC 52 clipboard: off"
			}
			m.persist()
			return m, nil
		case paToggleMouse:
			// Plan 08f G.2: Bubble Tea has no opentui-style selection model;
			// native terminal drag-select requires mouse capture off (or
			// Shift+drag while capture is on). OPENCODE_DISABLE_MOUSE wins.
			if os.Getenv("OPENCODE_DISABLE_MOUSE") != "" {
				m.status = "mouse capture forced off (OPENCODE_DISABLE_MOUSE)"
				return m, nil
			}
			m.mouseDisabled = !m.mouseDisabled
			if m.mouseDisabled {
				m.status = "text selection: on (drag to select; clicks/hover off)"
			} else {
				m.status = "text selection: off (Shift+drag still selects)"
			}
			m.persist()
			return m, nil
		case paToggleAnimations:
			// app.toggle.animations (plan 08f H7 / G.11). --no-anim still
			// forces animations off — the palette entry is a no-op then.
			if m.cfg.NoAnim {
				m.status = "animations forced off (--no-anim)"
				return m, nil
			}
			m.noAnim = !m.noAnim
			if m.noAnim {
				m.status = "animations: off"
			} else {
				m.status = "animations: on"
			}
			m.persist()
			m = m.rerenderChrome()
			return m, m.maybeKickAnim()
		case paToggleFileContext:
			// app.toggle.file_context (plan 08f H7 / G.11) — no render
			// consumer yet; toggle+persist ahead of the feature landing.
			m.fileContextEnabled = !m.fileContextEnabled
			if m.fileContextEnabled {
				m.status = "file context: on"
			} else {
				m.status = "file context: off"
			}
			m.persist()
			return m, nil
		case paToggleDiffTree:
			// Closest Opcode42 surface to app.toggle.diffwrap: Opcode42 has no
			// diff line-wrap mode, so this reuses the diff reviewer's
			// file-tree pane preference (same field as the diff 't' key).
			m.diffTreeHidden = !m.diffTreeHidden
			if m.diff.open {
				m.diff.showTree = !m.diffTreeHidden
			}
			if m.diffTreeHidden {
				m.status = "diff file tree: hidden"
			} else {
				m.status = "diff file tree: shown"
			}
			m.persist()
			m = m.rerenderChrome()
			return m, nil
		case paTogglePasteSummary:
			// app.toggle.paste_summary (plan 08f H7 / G.11).
			m.pasteSummaryEnabled = !m.pasteSummaryEnabled
			if m.pasteSummaryEnabled {
				m.status = "paste summary: on"
			} else {
				m.status = "paste summary: off"
			}
			m.persist()
			return m, nil
		case paToggleSessionDirFilter:
			// app.toggle.session_directory_filter (plan 08f H7 / G.11) — no
			// render consumer yet; toggle+persist ahead of the feature landing.
			m.sessionDirFilterEnabled = !m.sessionDirFilterEnabled
			if m.sessionDirFilterEnabled {
				m.status = "session directory filter: on"
			} else {
				m.status = "session directory filter: off"
			}
			m.persist()
			return m, nil
		case paThemeSwitchMode:
			// theme.switch_mode (plan 08f H7 / G.12): flip the dark/light
			// mode and re-resolve the active theme for the other mode.
			// Native opcode42-dark/light are mode-specific names (not dual
			// variants of one name), so also swap the theme name itself.
			m.termDark = !m.termDark
			m = m.applyThemeForMode(m.themeName, m.termDark)
			if m.termDark {
				m.status = "theme mode: dark"
			} else {
				m.status = "theme mode: light"
			}
			m.persist()
			return m, nil
		case paThemeModeLock:
			// theme.mode.lock (plan 08f H7 / G.12): pin/unpin the current
			// dark/light mode across launches.
			m.themeModeLocked = !m.themeModeLocked
			switch {
			case m.themeModeLocked && m.termDark:
				m.status = "theme mode locked · dark"
			case m.themeModeLocked:
				m.status = "theme mode locked · light"
			default:
				m.status = "theme mode unlocked"
			}
			m.persist()
			return m, nil
		}
	case modalSessions:
		if m.native != nil && m.nativeSessionsCursor != "" && !m.view.sessionsSubtree && m.modalSel == len(m.orderedSessions()) {
			return m, m.loadNativeSessions()
		}
		m.modal = modalNone
		if id := m.sessionIDAtModalSel(); id != "" {
			if m.nativeMode {
				m, cmd := m.openSession(id)
				return m.rerenderFull(), cmd
			}
			m.cfg.SessionID = id
			m.screen = ScreenSession
			// Plan 20: session switch → re-render all (the subsequent
			// messagesLoadedMsg will trigger another re-render once the
			// stream is loaded).
			m = m.rerenderFull()
			return m, m.readSessionHistory(m.cfg.SessionID)
		}
	case modalModels:
		m.modal = modalNone
		if m.modalSel < len(m.choices) {
			ch := m.choices[m.modalSel]
			m.model = promptModel{Provider: ch.Provider, Model: ch.Model} // switching model resets the variant
			m.nativeModelPicked = m.nativeMode
			m.status = "model · " + m.model.label()
			m.persist() // remember the model across runs
			// Plan 20: model changed → re-render footer (status bar shows the
			// model) + sidebar (context limit reads m.model).
			m = m.rerenderFull()
		}
	case modalAgents:
		m.modal = modalNone
		if m.modalSel < len(m.agents) {
			m.agent = m.agents[m.modalSel].name
			m.nativeAgentPicked = m.nativeMode
			m.status = "agent · " + m.agent
			// Plan 20: agent changed → re-render footer (status bar mode chip).
			m = m.rerenderChrome()
		}
	case modalThemes:
		m.modal = modalNone
		if ps := theme.Palettes(); m.modalSel < len(ps) {
			m = m.applyTheme(ps[m.modalSel].Name, ps[m.modalSel].Palette)
			m.status = "theme · " + m.themeName
			m.persist() // remember the theme across runs
		}
	case modalTimeline:
		items := m.timelineItems()
		if m.modalSel < len(items) {
			// DialogMessage (plan 08f H9) — open revert/copy/fork actions
			// for the selected user turn (opencode dialog-timeline.tsx).
			m.messageActionID = items[m.modalSel].messageID
			m = m.openModal(modalMessage, 0)
			return m, nil
		}
		if m.nativeMode && m.revertMessageID != "" {
			return m.openModal(modalStagedRevert, 0), nil
		}
		m.modal = modalNone
	case modalStagedRevert:
		if m.modalSel == 1 {
			return m.openModal(modalConfirmRevert, 0), nil
		}
		m.modal = modalNone
		return m, m.requestRevert(clearNativeRevert, "")
	case modalConfirmRevert:
		if m.modalSel == 1 {
			m.modal = modalNone
			return m, m.requestRevert(commitNativeRevert, "")
		}
		return m.openModal(modalStagedRevert, 0), nil
	case modalMessage:
		id := m.messageActionID
		sel := m.modalSel
		m.modal, m.modalSel, m.messageActionID = modalNone, 0, ""
		switch sel {
		case 0: // Revert
			if id == "" {
				return m, nil
			}
			// opencode DialogMessage setPrompt: restore the turn's text into
			// the composer so the user can edit and resubmit after revert.
			if txt := m.userPromptText(id); txt != "" {
				m.input.SetValue(txt)
				m.input.CursorEnd()
				m = m.resizeComposer()
			}
			m.status = "reverting…"
			m = m.rerenderChrome()
			return m, m.requestRevert(stageNativeRevert, id)
		case 1: // Copy
			if txt := m.userPromptText(id); txt != "" {
				m.status = "copied turn"
				m = m.rerenderChrome()
				return m, copyClipboardCmd(txt, m.osc52Enabled)
			}
			return m, nil
		case 2: // Fork (anchored)
			if id == "" || m.cfg.SessionID == "" {
				return m, nil
			}
			m.status = "forking…"
			m = m.rerenderChrome()
			return m, m.forkSession(m.cfg.SessionID, id, m.userPromptText(id))
		case 3: // View turn changes
			if m.nativeMode && id != "" {
				return m.openNativeTurnDiff(id)
			}
		}
	case modalFork:
		sel := m.modalSel
		m.modal, m.modalSel = modalNone, 0
		if m.cfg.SessionID == "" {
			return m, nil
		}
		m.status = "forking…"
		m = m.rerenderChrome()
		if sel == 0 {
			// Full session (no message anchor).
			return m, m.forkSession(m.cfg.SessionID, "", "")
		}
		items := m.timelineItems()
		// Rows after "Full session" are newest-first (opencode reverse()).
		idx := len(items) - sel
		if idx < 0 || idx >= len(items) {
			return m, nil
		}
		id := items[idx].messageID
		return m, m.forkSession(m.cfg.SessionID, id, m.userPromptText(id))
	case modalVariant:
		vs := m.activeVariants()
		m.modal = modalNone
		if m.modalSel < len(vs) {
			m.model.Variant = vs[m.modalSel]
			m.nativeModelPicked = m.nativeMode
			m.status = "variant · " + m.model.Variant
			m.persist()
			// Plan 20: variant changed → re-render footer (status bar variant
			// chip).
			m = m.rerenderChrome()
		}
	case modalStash:
		i := m.modalSel
		m.modal, m.modalSel = modalNone, 0
		m = m.popStash(i)
		// Plan 20: composer text + status changed → re-render footer.
		m = m.rerenderChrome()
		return m, nil
	case modalStatus, modalMCP, modalSkills, modalHelp:
		m.modal = modalNone // read-only — enter just closes
	case modalConnect:
		// Selecting a discovered server: build http://<host>:<port> and dial
		// it. The connect path is identical to a CLI --url connect: rebuild
		// the client, re-issue the health + SSE bootstrap, and pin the URL.
		if m.modalSel >= len(m.discoveredServers) {
			var cmd tea.Cmd
			m, cmd = m.closeConnectModal()
			return m, cmd
		}
		svc := m.discoveredServers[m.modalSel]
		return m.connectTo("http://" + svc.Host + ":" + strconv.Itoa(svc.Port))
	case modalRename:
		title := strings.TrimSpace(m.renameInput.Value())
		id := m.cfg.SessionID
		m.modal, m.renameInput = modalNone, blurInput(m.renameInput)
		if title != "" && id != "" {
			return m, m.renameSession(id, title)
		}
	}
	return m, nil
}

// blurInput clears the value + focus of a text input (reset between uses).
func blurInput(ti textinput.Model) textinput.Model {
	ti.Blur()
	ti.SetValue("")
	return ti
}

// modalPanelBuild is the result of buildModalPanel: the rendered (but not yet
// centered) panel string, plus the row-selection geometry needed to map a
// mouse Y to a modalSel index (plan 08f H4 / G.3). rowFirstLine is the line
// index — 0-based, counted within the panel's JoinVertical content, i.e.
// before the border+padding wrapper is applied — of the first VISIBLE
// selectable row; rowStart/rowEnd is the [start,end) window of modalSel
// values currently shown (from windowAround/the connect list window). ok is
// false when the modal has no selectable rows to hover/click (e.g. the
// rename text-input overlay, or an empty connect server list).
type modalPanelBuild struct {
	panel                          string
	rowFirstLine, rowStart, rowEnd int
	ok                             bool
}

// buildModalPanel builds the active modal's panel content. It is the single
// source of truth for the modal's on-screen layout: modalView() wraps the
// panel with centerScreen for rendering, and modalRowAtY() (H4) uses the same
// row geometry to hit-test a mouse click/hover — so the two can never drift
// out of sync.
func (m Model) buildModalPanel() modalPanelBuild {
	s := m.styles
	ink := s.On(s.P.BgElev) // all nested text must pin BgElev (not stream Bg)

	// innerWidth is the usable content width inside Padding(1,2): width - 2*2 = width-4.
	// All rows are padded/truncated to innerWidth for uniform background fill.
	const (
		width      = 56
		innerWidth = width - 4 // width minus 2×horizontal padding (Padding(1,2) → 2 cols each side)
	)

	// surfaceRow renders a plain (non-selected) row with the panel surface
	// background so every trailing cell is painted. Each call returns a string
	// whose visible width == innerWidth. (plan 08c M8)
	surfaceRow := func(content string) string {
		return ink.Row(innerWidth, content)
	}

	// The rename overlay is a single text field, not a list — no selectable
	// rows to hover/click.
	if m.modal == modalRename || m.modal == modalNativeAuth {
		title, field, footer := "Rename session", m.renameInput.View(), "enter save · esc cancel"
		if m.modal == modalNativeAuth {
			title, field, footer = "Check the OpenCode server password", m.nativePasswordInput.View(), "enter connect · esc cancel"
		}
		body := lipgloss.JoinVertical(lipgloss.Left,
			surfaceRow(ink.Section.Render(title)),
			surfaceRow(""),
			field,
			surfaceRow(""),
			surfaceRow(ink.Faint.Render(footer)),
		)
		panel := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(s.P.BorderActive).
			BorderBackground(s.P.BgElev).
			Background(s.P.BgElev).
			Padding(1, 2).Width(width + 2).Render(body) // v2: +2 for the border cols Width now includes
		return modalPanelBuild{panel: panel}
	}

	// The connect overlay (plan 08e §D2) is a manual URL field + a nearby-
	// servers list. It has its own layout (a header, a focused/unfocused text
	// input, a sub-header, the server list, and a footer hint) rather than the
	// plain title+rows+footer shape — so it's handled here, before the generic
	// list path. Tab toggles focus between the URL field and the server list;
	// m.connectFieldFocus tracks which side owns the cursor.
	if m.modal == modalConnect {
		var lines []string
		lines = append(lines, surfaceRow(ink.Section.Render("Connect")))
		lines = append(lines, surfaceRow(""))
		lines = append(lines, surfaceRow(ink.Faint.Render("Daemon URL")))
		lines = append(lines, m.connectURLInput.View())
		if m.connectError != "" {
			lines = append(lines, surfaceRow(ink.Faint.Render(m.connectError)))
		}
		lines = append(lines, surfaceRow(""))
		lines = append(lines, surfaceRow(ink.Faint.Render("Nearby servers")))
		var rowFirstLine, start, end int
		if len(m.discoveredServers) == 0 {
			hint := "(browsing…)"
			if m.discoverCtx == nil {
				hint = "(discovery disabled)"
			}
			lines = append(lines, surfaceRow(ink.Faint.Render(hint)))
		} else {
			const maxRows = 10
			start, end = windowFrom(m.modalListOff, len(m.discoveredServers), maxRows)
			if start > 0 {
				lines = append(lines, surfaceRow(ink.Faint.Render("↑ more")))
			}
			rowFirstLine = len(lines)
			for i := start; i < end; i++ {
				row := m.connectRowLabel(m.discoveredServers[i])
				if i == m.modalSel && !m.connectFieldFocus {
					lines = append(lines, s.Selection.Width(innerWidth).Render(" "+row))
				} else {
					lines = append(lines, surfaceRow(ink.Base.Render(" "+row)))
				}
			}
			if end < len(m.discoveredServers) {
				lines = append(lines, surfaceRow(ink.Faint.Render("↓ more")))
			}
		}
		lines = append(lines, surfaceRow(""))
		lines = append(lines, surfaceRow(ink.Faint.Render("enter connect · tab URL/list · esc close")))
		panel := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(s.P.BorderActive).
			BorderBackground(s.P.BgElev).
			Background(s.P.BgElev).
			Padding(1, 2).Width(width + 2).
			Render(lipgloss.JoinVertical(lipgloss.Left, lines...))
		return modalPanelBuild{panel: panel, rowFirstLine: rowFirstLine, rowStart: start, rowEnd: end, ok: end > start}
	}

	title, rows, footer := m.modalItems()

	// Window long lists around the selection so a provider with hundreds of
	// models (or many sessions) can't overflow the panel. The help overlay
	// (plan 08e §F3) is excepted: it lists the full keybind surface (~40
	// rows) and the value is discoverability — windowing would hide most of
	// the keybinds the user wants to discover. The panel grows to fit (up
	// to the screen height; centerScreen clamps it).
	const maxRows = 12
	windowMax := maxRows
	if m.modal == modalHelp {
		windowMax = len(rows)
	}
	// Sticky window: keyboard scrolls modalListOff; hover only moves the
	// highlight inside the current window (no windowAround recenter).
	start, end := windowFrom(m.modalListOff, len(rows), windowMax)
	windowed := len(rows) > windowMax

	var lines []string

	// Title row + a blank gap line — matches opencode dialog-select.tsx layout
	// which renders a bold title above the filter input and list body.
	lines = append(lines, surfaceRow(ink.Section.Render(title)))
	lines = append(lines, surfaceRow(""))

	// Filter affordance: a "/" hint that signals the list is filterable by
	// typing — mirrors opencode's dialog-select.tsx filter input affordance
	// (lines 363–389).
	if isFilterableModal(m.modal) && (!m.nativeMode || m.modal == modalPalette) {
		search := "Search  /"
		if m.nativeMode && m.paletteQuery != "" {
			search = "Search  " + m.paletteQuery
		}
		lines = append(lines, surfaceRow(ink.Faint.Render(truncate(search, innerWidth-2))))
		lines = append(lines, surfaceRow(""))
	}

	// Always reserve the ↑/↓ cue slots while the list is windowed so scrolling
	// does not change panel height (those lines used to appear/disappear).
	if windowed {
		if start > 0 {
			lines = append(lines, surfaceRow(ink.Faint.Render("↑ more")))
		} else {
			lines = append(lines, surfaceRow(""))
		}
	}
	rowFirstLine := len(lines)
	for i := start; i < end; i++ {
		// Truncate to one line so a long label can't wrap and inflate height
		// when that row scrolls into (or is selected in) the window.
		label := truncate(rows[i], innerWidth-1)
		if i == m.modalSel {
			// Selection bar: amber bg, dark bold text — full inner width so the
			// highlight extends to the right edge of the panel.
			lines = append(lines, s.Selection.Width(innerWidth).Render(" "+label))
		} else {
			// Non-selected rows: surface-filled so no transparent trailing cells.
			lines = append(lines, surfaceRow(ink.Base.Render(" "+label)))
		}
	}
	// Pad short windows so the list band is always maxRows tall when windowed
	// (e.g. after filtering left fewer than maxRows — keep chrome stable for
	// the common scroll-through-full-list case; short filtered lists still
	// shrink via windowed=false above).
	if windowed {
		for pad := end - start; pad < windowMax; pad++ {
			lines = append(lines, surfaceRow(""))
		}
		if end < len(rows) {
			lines = append(lines, surfaceRow(ink.Faint.Render("↓ more")))
		} else {
			lines = append(lines, surfaceRow(""))
		}
	}
	lines = append(lines, surfaceRow(""))
	lines = append(lines, surfaceRow(ink.Faint.Render(footer)))

	panel := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(s.P.BorderActive).
		BorderBackground(s.P.BgElev).
		Background(s.P.BgElev).
		Padding(1, 2).
		Width(width + 2). // v2: +2 for the border cols Width now includes
		Render(lipgloss.JoinVertical(lipgloss.Left, lines...))

	return modalPanelBuild{panel: panel, rowFirstLine: rowFirstLine, rowStart: start, rowEnd: end, ok: end > start}
}

// modalView renders the active modal as a centered panel over the background.
//
// Border: rounded border with BorderActive color (brighter than Border) to
// signal an "owned surface" — mirrors opencode's dialog-select.tsx which uses a
// themed border.
//
// Surface fill: every row is rendered through Surface(BgElev) padded to the
// inner content width so the panel background is uniform — no transparent
// trailing cells on light terminals. (plan 08c M8 Tier 0 fill rule)
//
// Filter affordance: a "Search  /" hint below the title signals that typing
// filters the list — mirrors opencode's dialog-select.tsx filter input rendering.
//
// Selected row: s.Selection already provides the amber selection bar;
// Surface(BgElev) is applied to non-selected rows so they too have a fill.
func (m Model) modalView() string {
	return centerScreen(m.width, m.height, m.buildModalPanel().panel)
}

// modalRowAtY maps a mouse position to a modalSel row index for hover/click
// (plan 08f H4 / G.3). It rebuilds the modal panel via buildModalPanel — the
// same code path modalView() renders — so the row geometry always matches
// what's on screen, then locates the panel's on-screen origin the same way
// lipgloss.Place centers it (centeredCardPos mirrors Place's Center math).
// Returns ok=false when the modal has no rows (e.g. the rename overlay) or
// the point falls outside the row band.
func (m Model) modalRowAtY(x, y int) (int, bool) {
	if m.modal == modalNone {
		return 0, false
	}
	b := m.buildModalPanel()
	if !b.ok {
		return 0, false
	}
	px, py, ok := centeredCardPos(m.width, m.height, b.panel)
	if !ok {
		return 0, false
	}
	pw, ph := lipgloss.Width(b.panel), lipgloss.Height(b.panel)
	if x < px || x >= px+pw || y < py || y >= py+ph {
		return 0, false
	}
	const borderAndPadTop = 2 // 1 border row + 1 Padding(1,2) top row
	contentLine := y - py - borderAndPadTop
	if contentLine < 0 {
		return 0, false
	}
	rowOffset := contentLine - b.rowFirstLine
	if rowOffset < 0 {
		return 0, false
	}
	row := b.rowStart + rowOffset
	if row < b.rowStart || row >= b.rowEnd {
		return 0, false
	}
	return row, true
}

// isFilterableModal returns true for dialogs where typing filters the list —
// matches the subset of opencode dialogs that render a filter input
// (dialog-model, dialog-theme-list, dialog-agent, dialog-session-list,
// dialog-stash). Read-only or single-action modals (status, help, MCP,
// skills, timeline, rename, variant) don't benefit from a search hint.
func isFilterableModal(k modalKind) bool {
	switch k {
	case modalPalette, modalModels, modalThemes, modalAgents, modalSessions, modalStash:
		return true
	default:
		return false
	}
}
