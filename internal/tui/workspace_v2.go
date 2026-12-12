package tui

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeWorkspacePicker struct {
	generation uint64
	loading    bool
	err        error
	projects   []openv2.Project
	project    openv2.Project
	locations  []string
}

type nativeProjectsMsg struct {
	client     *openv2.Client
	generation uint64
	projects   []openv2.Project
	err        error
}

type nativeWorktreesMsg struct {
	client     *openv2.Client
	generation uint64
	worktrees  []openv2.Worktree
	err        error
}

type nativeWorkspaceMsg struct {
	client     *openv2.Client
	generation uint64
	location   openv2.Location
	page       openv2.Page[openv2.Session]
	err        error
}

func (m Model) openNativeWorkspacePicker() (tea.Model, tea.Cmd) {
	if m.native == nil || m.serverVersion == "" {
		return m, nil
	}
	m.nativeWorkspacePicker = nativeWorkspacePicker{generation: m.nativeWorkspacePicker.generation + 1, loading: true}
	m = m.openModal(modalNativeProjects, 0)
	return m, func() tea.Msg {
		projects, err := m.native.Projects(m.ctx)
		return nativeProjectsMsg{client: m.native, generation: m.nativeWorkspacePicker.generation, projects: projects, err: err}
	}
}

func (m Model) ownsNativeWorkspaceResult(client *openv2.Client, generation uint64, modal modalKind) bool {
	return client == m.native && generation == m.nativeWorkspacePicker.generation && m.modal == modal
}

func (m Model) nativeProjectsResult(msg nativeProjectsMsg) (tea.Model, tea.Cmd) {
	if !m.ownsNativeWorkspaceResult(msg.client, msg.generation, modalNativeProjects) {
		return m, nil
	}
	m.nativeWorkspacePicker.loading, m.nativeWorkspacePicker.err = false, msg.err
	for _, project := range msg.projects {
		if project.Canonical != "" {
			m.nativeWorkspacePicker.projects = append(m.nativeWorkspacePicker.projects, project)
		}
	}
	slices.SortStableFunc(m.nativeWorkspacePicker.projects, func(a, b openv2.Project) int {
		return cmp.Compare(a.Canonical, b.Canonical)
	})
	return m.rerenderChrome(), nil
}

func (m Model) nativeWorktreesResult(msg nativeWorktreesMsg) (tea.Model, tea.Cmd) {
	if !m.ownsNativeWorkspaceResult(msg.client, msg.generation, modalNativeWorktrees) {
		return m, nil
	}
	picker := &m.nativeWorkspacePicker
	picker.loading, picker.err = false, msg.err
	locations := []string{picker.project.Canonical}
	for _, tree := range msg.worktrees {
		locations = append(locations, tree.Directory)
	}
	locations = append(locations, picker.project.Sandboxes...)
	seen := make(map[string]bool)
	for _, location := range locations {
		if location != "" && !seen[location] {
			picker.locations = append(picker.locations, location)
			seen[location] = true
		}
	}
	return m.rerenderChrome(), nil
}

func (m Model) nativeWorkspaceItems() (string, []string, string) {
	picker := m.nativeWorkspacePicker
	title := "Projects"
	var rows []string
	if m.modal == modalNativeWorktrees {
		title = "Workspaces"
		for _, directory := range picker.locations {
			label := nativeWorkspaceLabel(directory)
			if directory == m.cfg.Directory {
				label = "● " + label
			}
			rows = append(rows, label)
		}
	} else {
		for _, project := range picker.projects {
			label := nativeWorkspaceLabel(project.Canonical)
			if project.Name != "" {
				label = project.Name + " · " + label
			}
			rows = append(rows, label)
		}
	}
	if picker.loading {
		return title, []string{"Loading…"}, "esc close"
	}
	if len(rows) == 0 {
		if picker.err != nil {
			return title, []string{picker.err.Error()}, "esc close"
		}
		return title, []string{"No " + title}, "esc close"
	}
	return title, rows, "enter select · esc close"
}

func nativeWorkspaceLabel(directory string) string {
	trimmed := strings.TrimRight(directory, `/\`)
	index := strings.LastIndexAny(trimmed, `/\`)
	if index < 0 {
		return directory
	}
	return trimmed[index+1:] + " · " + collapseHome(directory)
}

func (m Model) selectNativeWorkspace() (tea.Model, tea.Cmd) {
	picker := m.nativeWorkspacePicker
	if picker.loading || m.native == nil || m.nativeSending {
		return m, nil
	}
	if m.modal == modalNativeProjects {
		if m.modalSel >= len(picker.projects) {
			return m, nil
		}
		project := picker.projects[m.modalSel]
		m.nativeWorkspacePicker = nativeWorkspacePicker{generation: picker.generation, project: project, loading: true}
		m = m.openModal(modalNativeWorktrees, 0)
		return m, func() tea.Msg {
			worktrees, err := m.native.Worktrees(m.ctx, project.ID)
			return nativeWorktreesMsg{client: m.native, generation: picker.generation, worktrees: worktrees, err: err}
		}
	}
	if m.modalSel >= len(picker.locations) {
		return m, nil
	}
	directory := picker.locations[m.modalSel]
	m.nativeWorkspacePicker.loading = true
	return m, func() tea.Msg {
		location, page, err := readNativeWorkspace(m.ctx, m.native, directory)
		if err == nil && location.Project.ID != picker.project.ID {
			err = errors.New("workspace belongs to a different project")
		}
		return nativeWorkspaceMsg{client: m.native, generation: picker.generation, location: location, page: page, err: err}
	}
}

func (m Model) nativeWorkspaceResult(msg nativeWorkspaceMsg) (tea.Model, tea.Cmd) {
	if !m.ownsNativeWorkspaceResult(msg.client, msg.generation, modalNativeWorktrees) {
		return m, nil
	}
	m.nativeWorkspacePicker.loading, m.nativeWorkspacePicker.err = false, msg.err
	if msg.err != nil {
		m.status = msg.err.Error()
		return m.rerenderChrome(), nil
	}
	m.modal = modalNone
	if msg.location.Directory == m.cfg.Directory {
		return m.rerenderChrome(), nil
	}
	m = m.saveNativeDraft(m.cfg.SessionID)
	cleanup := m.closePTY()
	m.cfg.Directory, m.cfg.SessionID = msg.location.Directory, ""
	m.screen, m.view.bgPulse = ScreenSplash, true
	m.nativeHistoryCursor, m.nativeSessionsCursor = "", msg.page.Cursor.Next
	m.nativeHistoryEpoch++
	m.nativePrompt, m.nativeForms = nil, nil
	m.nativeForm = nativeFormEditor{}
	m.choices, m.agents, m.commands = nil, nil, nil
	m.mcpServers, m.skills = nil, nil
	m.store = newStore()
	for _, row := range msg.page.Data {
		m.store.sessions = upsertSession(m.store.sessions, nativeSession(row))
	}
	m.store.version++
	m = m.restoreNativeDraft("")
	return m.rerenderFull(), tea.Batch(cleanup, m.requestModels(), m.requestAgents(), m.requestNativeCommands(), m.requestMCP())
}

func (m Model) refreshNativeSessions() tea.Cmd {
	if m.native == nil {
		return nil
	}
	return func() tea.Msg {
		_, page, err := readNativeWorkspace(m.ctx, m.native, m.cfg.Directory)
		return nativeSessionsMsg{client: m.native, directory: m.cfg.Directory, page: page, err: err, refresh: true}
	}
}
