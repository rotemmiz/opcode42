package tui

import (
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	opcode42client "github.com/rotemmiz/opcode42/sdk/go"
)

// Slash commands: typing "/" in the composer opens an autocomplete popup of
// built-in TUI actions plus the daemon's commands (GET /command). Up/down move,
// tab completes the name, enter runs, esc dismisses (design app.jsx:249).

type slashKind int

const (
	slashBuiltin slashKind = iota // maps to a client action (a modal/new-session)
	slashDaemon                   // a daemon command, run via POST /session/:id/command
)

type slashItem struct {
	name string // "/new", "/init" (leading slash included)
	desc string
	kind slashKind
}

// builtinCommands are client-side actions surfaced as slash commands. They reuse
// the existing modals so "/models" == ctrl+p → Switch model, etc.
var builtinCommands = []slashItem{
	{name: "/new", desc: "Start a new session", kind: slashBuiltin},
	{name: "/sessions", desc: "Switch session", kind: slashBuiltin},
	{name: "/models", desc: "Switch model", kind: slashBuiltin},
	{name: "/agents", desc: "Switch agent", kind: slashBuiltin},
	{name: "/themes", desc: "Switch theme", kind: slashBuiltin},
	{name: "/timeline", desc: "Revert to a turn", kind: slashBuiltin},
	{name: "/diff", desc: "Review working-tree changes", kind: slashBuiltin},
	{name: "/terminal", desc: "Open an embedded terminal", kind: slashBuiltin},
	{name: "/variant", desc: "Pick a model variant", kind: slashBuiltin},
	{name: "/stash", desc: "Stashed prompt drafts", kind: slashBuiltin},
	{name: "/status", desc: "Connection status", kind: slashBuiltin},
	{name: "/connect", desc: "Connect to a daemon (mDNS + URL)", kind: slashBuiltin},
	{name: "/help", desc: "Keybindings & commands reference", kind: slashBuiltin},
	{name: "/share", desc: "Share the current session", kind: slashBuiltin},
	{name: "/unshare", desc: "Revoke the session share link", kind: slashBuiltin},
	{name: "/compact", desc: "Summarize / compact context", kind: slashBuiltin},
	{name: "/export", desc: "Copy the full transcript", kind: slashBuiltin},
	{name: "/copy", desc: "Copy the full transcript", kind: slashBuiltin},
	{name: "/docs", desc: "Open documentation in the browser", kind: slashBuiltin},
}

var persistentTerminalCommands = []slashItem{
	{name: "/persistent-terminal", desc: "Open the session’s persistent terminal", kind: slashBuiltin},
	{name: "/detach-terminal", desc: "Detach from the persistent terminal", kind: slashBuiltin},
	{name: "/takeover-terminal", desc: "Take control of the persistent terminal", kind: slashBuiltin},
	{name: "/close-persistent-terminal", desc: "Remove the persistent terminal", kind: slashBuiltin},
}

var nativeWorkspaceCommands = []slashItem{
	{name: "/workspaces", desc: "Choose a project or worktree", kind: slashBuiltin},
	{name: "/inbox", desc: "Manage queued session requests", kind: slashBuiltin},
}

// acMode is what the composer popup is completing.
type acMode int

const (
	acSlash   acMode = iota // "/" commands (slash items)
	acMention               // "@" file references (file paths)
)

// autocomplete is the composer's slash/@-mention popup state (value type —
// copied with the Model, no shared pointer to alias across Bubble Tea updates).
type autocomplete struct {
	open  bool
	mode  acMode
	items []slashItem // acSlash
	files []string    // acMention
	sel   int
}

// count is the number of selectable rows in the active mode.
func (a autocomplete) count() int {
	if a.mode == acMention {
		return len(a.files)
	}
	return len(a.items)
}

const (
	maxSlashRows   = 8
	maxMentionRows = 8
)

// commandsLoadedMsg carries the daemon command list (GET /command).
type commandsLoadedMsg struct {
	items []slashItem
	err   error
}

// loadCommandsCmd fetches the daemon's commands and tags them as slashDaemon.
func loadCommandsCmd(ctx context.Context, c *opcode42client.Opcode42Client) tea.Cmd {
	return func() tea.Msg {
		var raw []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		if err := c.GetJSON(ctx, "/command", &raw); err != nil {
			return commandsLoadedMsg{err: err}
		}
		items := make([]slashItem, 0, len(raw))
		for _, r := range raw {
			if r.Name == "" {
				continue
			}
			items = append(items, slashItem{name: "/" + r.Name, desc: r.Description, kind: slashDaemon})
		}
		return commandsLoadedMsg{items: items}
	}
}

// commandBody is the POST /session/:id/command request (command + arguments are
// required; model/agent are left to the daemon/agent default).
type commandBody struct {
	Command   string `json:"command"`
	Arguments string `json:"arguments"`
}

// runCommandCmd runs a daemon command in an existing session.
func runCommandCmd(ctx context.Context, c *opcode42client.Opcode42Client, sessionID, command, arguments string) tea.Cmd {
	return func() tea.Msg {
		err := c.PostJSON(ctx, "/session/"+sessionID+"/command", commandBody{Command: command, Arguments: arguments}, nil)
		return promptSentMsg{err: err}
	}
}

// createSessionForCommandCmd creates a session, carrying a command to run next.
func createSessionForCommandCmd(ctx context.Context, c *opcode42client.Opcode42Client, command, arguments string) tea.Cmd {
	return func() tea.Msg {
		var ss Session
		err := c.PostJSON(ctx, "/session", map[string]any{}, &ss)
		return sessionCreatedMsg{session: ss, command: command, arguments: arguments, err: err}
	}
}

// filterSlash returns the built-in + daemon commands whose name (minus the
// leading slash) starts with q, built-ins first.
func filterSlash(q string, daemon []slashItem, available ...slashItem) []slashItem {
	q = strings.ToLower(q)
	var out []slashItem
	for _, group := range [][]slashItem{builtinCommands, available, daemon} {
		for _, it := range group {
			if strings.HasPrefix(strings.ToLower(it.name[1:]), q) {
				out = append(out, it)
			}
		}
	}
	return out
}

// slashArguments is the text after the command word (the $ARGUMENTS payload).
func slashArguments(text string) string {
	text = strings.TrimPrefix(text, "/")
	if i := strings.IndexAny(text, " \t"); i >= 0 {
		return strings.TrimSpace(text[i+1:])
	}
	return ""
}

// refreshAutocomplete recomputes the popup from the composer text: a single "/…"
// token opens the (synchronous) slash list; a trailing "@token" opens the
// (asynchronous) file picker by dispatching a search; otherwise it closes.
func (m Model) refreshAutocomplete() (Model, tea.Cmd) {
	v := m.input.Value()

	// Slash: the whole value is one "/command" token.
	if strings.HasPrefix(v, "/") && !strings.ContainsAny(v, "\n") {
		q := v[1:]
		if i := strings.IndexAny(q, " \t"); i >= 0 {
			q = q[:i] // only the command word filters; args come after a space
		}
		var available []slashItem
		if m.nativeMode {
			available = append(available, nativeWorkspaceCommands...)
		}
		if m.nativePersistentPTYAvailable {
			available = append(available, persistentTerminalCommands...)
		}
		if items := filterSlash(q, m.commands, available...); len(items) > 0 {
			if len(items) > maxSlashRows {
				items = items[:maxSlashRows]
			}
			m.ac = autocomplete{open: true, mode: acSlash, items: items, sel: clampSel(m.ac.sel, len(items))}
			return m, nil
		}
	}

	// Mention: a trailing "@token" anywhere in the text → async file search. Stay
	// open only while we have results to show (no invisible key-capturing popup);
	// filesFoundMsg opens/closes it when the search returns.
	if q, ok := mentionQuery(v); ok {
		m.ac = autocomplete{open: m.ac.mode == acMention && len(m.ac.files) > 0, mode: acMention, files: m.ac.files, sel: clampSel(m.ac.sel, len(m.ac.files))}
		if m.nativeMode {
			return m, m.requestNativeFiles(q)
		}
		return m, findFilesCmd(m.ctx, m.client, q, m.mcpResources)
	}

	m.ac = autocomplete{}
	return m, nil
}

// clampSel keeps a selection index within [0, n-1] (0 when empty).
func clampSel(sel, n int) int {
	if sel >= n {
		sel = n - 1
	}
	if sel < 0 {
		sel = 0
	}
	return sel
}

// handleAutocompleteKey consumes navigation/accept/dismiss keys while the popup
// is open. It returns handled=false for any other key so typing keeps filtering.
func (m Model) handleAutocompleteKey(msg tea.KeyMsg) (bool, tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "ctrl+p":
		if m.ac.sel > 0 {
			m.ac.sel--
		}
		var cmd tea.Cmd
		m, cmd = m.scheduleMentionPeek()
		return true, m, cmd
	case "down", "ctrl+n":
		if m.ac.sel < m.ac.count()-1 {
			m.ac.sel++
		}
		var cmd tea.Cmd
		m, cmd = m.scheduleMentionPeek()
		return true, m, cmd
	case "esc":
		m.ac = autocomplete{}
		return true, m, nil
	case "tab":
		if m.ac.mode == acMention {
			m = m.acceptMention()
			// Plan 20: composer text changed → re-render footer.
			m = m.rerenderChrome()
			return true, m, nil
		}
		m = m.completeSlash()
		// Plan 20: composer text changed → re-render footer.
		m = m.rerenderChrome()
		return true, m, nil
	case "enter":
		m, cmd := m.acceptAutocomplete()
		return true, m, cmd
	}
	return false, m, nil
}

// acceptAutocomplete runs the selected row's action — a mention insert or a
// slash-command run — and re-renders the footer for the composer/status
// change. Shared by the "enter" key (handleAutocompleteKey) and a mouse click
// on a row (plan 08f H4 / G.3), so both paths behave identically.
func (m Model) acceptAutocomplete() (Model, tea.Cmd) {
	if m.ac.mode == acMention {
		m = m.acceptMention()
		// Plan 20: composer text changed → re-render footer.
		m = m.rerenderChrome()
		return m, nil
	}
	nm, cmd := m.acceptSlash()
	m = nm.(Model)
	// Plan 20: composer text + status changed → re-render footer.
	m = m.rerenderChrome()
	return m, cmd
}

// acRowAtY maps a mouse position to an autocomplete row index for hover/click
// (plan 08f H4 / G.3). The popup renders at (acPopupX, acPopupY) with a
// 1-row top border and no vertical padding (Padding(0,1) is horizontal
// only — canvas.go autocompleteView), so row i sits at Y = acPopupY()+1+i.
// Returns ok=false when the popup is closed or the point falls outside it.
func (m Model) acRowAtY(x, y int) (int, bool) {
	if !m.ac.open {
		return 0, false
	}
	view := m.autocompleteView()
	if view == "" {
		return 0, false
	}
	px, py := m.acPopupX(), m.acPopupY()
	pw, ph := lipgloss.Width(view), lipgloss.Height(view)
	if x < px || x >= px+pw || y < py || y >= py+ph {
		return 0, false
	}
	const borderTop = 1
	row := y - py - borderTop
	if row < 0 || row >= m.ac.count() {
		return 0, false
	}
	return row, true
}

// completeSlash fills the composer with the selected command name (keeping the
// popup closed) so the user can type arguments after it.
func (m Model) completeSlash() Model {
	if m.ac.sel >= len(m.ac.items) {
		return m
	}
	m.input.SetValue(m.ac.items[m.ac.sel].name + " ")
	m.input.CursorEnd()
	m.ac = autocomplete{}
	return m.resizeComposer()
}

// acceptSlash runs the selected command: a built-in dispatches its client action;
// a daemon command runs via POST /session/:id/command (creating a session first
// if none is open).
func (m Model) acceptSlash() (tea.Model, tea.Cmd) {
	if m.ac.sel >= len(m.ac.items) {
		m.ac = autocomplete{}
		return m, nil
	}
	it := m.ac.items[m.ac.sel]
	args := slashArguments(m.input.Value())
	if m.nativeMode && it.kind == slashDaemon {
		return m.submitNativeCommand(it.name[1:], args)
	}
	m.ac = autocomplete{}
	m.input.SetValue("")
	m = m.resizeComposer()

	if it.kind == slashBuiltin {
		switch it.name {
		case "/new":
			return m, m.createSession()
		case "/sessions":
			m = m.openModal(modalSessions, 0)
			if m.nativeMode {
				return m, nil
			}
			return m, loadSessionsCmd(m.ctx, m.client)
		case "/models":
			m = m.openModal(modalModels, m.modelSelIndex())
			return m, m.requestModels()
		case "/agents":
			m = m.openModal(modalAgents, m.agentSelIndex())
			return m, m.requestAgents()
		case "/themes":
			m = m.openModal(modalThemes, m.themeSelIndex())
			return m, nil
		case "/timeline":
			m = m.openModal(modalTimeline, 0)
			return m, nil
		case "/diff":
			return m.openDiff()
		case "/terminal":
			return m.focusOrOpenPTY()
		case "/workspaces":
			return m.openNativeWorkspacePicker()
		case "/inbox":
			return m.openNativeInbox()
		case "/persistent-terminal":
			return m.openPersistentPTY()
		case "/detach-terminal":
			return m.detachPersistentPTY()
		case "/takeover-terminal":
			return m.takeoverPersistentPTY()
		case "/close-persistent-terminal":
			return m.deletePersistentPTY()
		case "/variant":
			m = m.openModal(modalVariant, m.variantSelIndex())
			return m, nil
		case "/stash":
			m = m.openModal(modalStash, 0)
			return m, nil
		case "/status":
			m = m.openModal(modalStatus, 0)
			return m, nil
		case "/connect":
			// Open the connect overlay (plan 08e §D2): mDNS browser + manual URL.
			m = m.openConnectModal()
			var cmd tea.Cmd
			if m.discoverCtx != nil {
				cmd = startDiscoverCmd(m.discoverCtx)
			}
			return m, cmd
		case "/help":
			// Open the help overlay (plan 08e §F3) — same target as F1 and
			// ctrl+x h. Static content generated from helpRows().
			m = m.openModal(modalHelp, 0)
			return m, nil
		case "/share":
			return m.shareOrCopyLink()
		case "/unshare":
			return m.unshareCurrent()
		case "/compact":
			return m.compactSession()
		case "/export", "/copy":
			return m.copyTranscript()
		case "/docs":
			return m, openDocsCmd()
		}
		return m, nil
	}

	command := it.name[1:]
	if m.cfg.SessionID == "" {
		return m, createSessionForCommandCmd(m.ctx, m.client, command, args)
	}
	return m, runCommandCmd(m.ctx, m.client, m.cfg.SessionID, command, args)
}

// autocompleteView renders the popup as a left-aligned panel above the composer
// (empty string when closed/empty). Width matches the input bar (opencode
// autocomplete.tsx: width = anchor.width); rows are truncated to that width.
func (m Model) autocompleteView() string {
	if !m.ac.open {
		return ""
	}
	s := m.styles

	// Build (name, desc) rows.
	type acRow struct{ name, desc string }
	var rows []acRow
	switch m.ac.mode {
	case acMention:
		if len(m.ac.files) == 0 {
			return "" // nothing matched (or still searching) — no panel
		}
		for _, f := range m.ac.files {
			rows = append(rows, acRow{name: f})
		}
	default: // acSlash
		if len(m.ac.items) == 0 {
			return ""
		}
		for _, it := range m.ac.items {
			rows = append(rows, acRow{name: it.name, desc: it.desc})
		}
	}

	// Match the composer elevated box width (barWidth). Fall back to the
	// stream column when the terminal hasn't been sized yet.
	outer := m.barWidth()
	if outer <= 5 {
		outer = m.contentWidth()
	}
	if outer < 20 {
		outer = 20
	}
	// Border(all) + Padding(0,1): v2 Width includes border cols → inner text
	// width is outer - 2 (borders) - 2 (pad) = outer - 4.
	inner := outer - 4
	if inner < 8 {
		inner = 8
	}

	// Pad command names to max+2 so descriptions share a column (opencode
	// autocomplete.tsx: display.padEnd(max + 2)). Mentions have no desc.
	nameCol := 0
	if m.ac.mode == acSlash {
		for _, r := range rows {
			if w := lipgloss.Width(r.name); w > nameCol {
				nameCol = w
			}
		}
		if nameCol > 0 {
			nameCol += 2
		}
	}

	var lines []string
	ink := s.On(s.P.BgElev) // nest text on elev — Base/Faint pin stream Bg by default
	for i, r := range rows {
		name := r.name
		if nameCol > 0 {
			name = padRight(name, nameCol)
		}
		if i == m.ac.sel {
			plain := name
			if r.desc != "" {
				plain += r.desc
			}
			lines = append(lines, s.Selection.Width(inner).Render(" "+truncate(plain, inner-1)))
			continue
		}
		nameBudget := inner - 1
		name = truncate(name, nameBudget)
		line := " " + ink.Base.Render(name)
		if r.desc != "" {
			rest := nameBudget - lipgloss.Width(name)
			if rest > 0 {
				line += ink.Faint.Render(truncate(r.desc, rest))
			}
		}
		lines = append(lines, ink.Row(inner, line))
	}

	return lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		BorderForeground(s.P.Border).
		BorderBackground(s.P.BgElev).
		Background(s.P.BgElev).
		Padding(0, 1).
		Width(outer).
		Render(lipgloss.JoinVertical(lipgloss.Left, lines...))
}
