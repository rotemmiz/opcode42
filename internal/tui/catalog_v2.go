package tui

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeModelsMsg struct {
	client   *openv2.Client
	location string
	models   []openv2.CatalogModel
	fallback *openv2.CatalogModel
	err      error
}

type nativeAgentsMsg struct {
	client   *openv2.Client
	location string
	agents   []openv2.CatalogAgent
	err      error
}

type nativeCommandRequest struct {
	client   *openv2.Client
	location string
}

type nativeCommandsMsg struct {
	request  *nativeCommandRequest
	commands []openv2.Command
	err      error
}

func (m Model) requestModels() tea.Cmd {
	if m.native == nil || m.serverVersion == "" {
		return nil
	}
	location := m.promptDirectory()
	return func() tea.Msg {
		models, err := m.native.Models(m.ctx, location)
		if err == nil && len(models) == 0 {
			// Discovery is available before the released catalog initializes.
			select {
			case <-m.ctx.Done():
				err = m.ctx.Err()
			case <-time.After(200 * time.Millisecond):
				models, err = m.native.Models(m.ctx, location)
			}
		}
		var fallback *openv2.CatalogModel
		if err == nil && !m.model.ok() {
			fallback, _ = m.native.DefaultModel(m.ctx, location)
		}
		return nativeModelsMsg{client: m.native, location: location, models: models, fallback: fallback, err: err}
	}
}

func (m Model) requestAgents() tea.Cmd {
	if m.native == nil || m.serverVersion == "" {
		return nil
	}
	location := m.promptDirectory()
	return func() tea.Msg {
		agents, err := m.native.Agents(m.ctx, location)
		return nativeAgentsMsg{client: m.native, location: location, agents: agents, err: err}
	}
}

func (m Model) requestNativeCommands() (Model, tea.Cmd) {
	if m.native == nil || m.serverVersion == "" {
		return m, nil
	}
	location := m.promptDirectory()
	if request := m.commandCatalog; request != nil && request.location != location {
		m.commands, m.commandCatalog = nil, nil
	}
	if m.commandCatalog != nil || m.commands != nil {
		return m, nil
	}
	request := &nativeCommandRequest{m.native, location}
	m.commandCatalog = request
	return m, func() tea.Msg {
		commands, err := request.client.Commands(m.ctx, location)
		return nativeCommandsMsg{request, commands, err}
	}
}

func (m Model) nativeCommandsResult(msg nativeCommandsMsg) (Model, tea.Cmd) {
	if msg.request == nil || msg.request != m.commandCatalog || msg.request.client != m.native ||
		msg.request.location != m.promptDirectory() {
		return m, nil
	}
	if msg.err != nil {
		m.commandCatalog = nil
		return m, nil
	}
	m.commands = make([]slashItem, 0, len(msg.commands))
	for _, item := range msg.commands {
		if item.Name != "" {
			m.commands = append(m.commands, slashItem{name: "/" + item.Name, desc: item.Description, kind: slashDaemon})
		}
	}
	if !m.slashPaletteActive() {
		return m, nil
	}
	m, cmd := m.refreshAutocomplete()
	return m.rerenderFooter(), cmd
}

func (m Model) invalidateNativeCommands() (Model, tea.Cmd) {
	m.commands, m.commandCatalog = nil, nil
	if m.slashPaletteActive() {
		return m.requestNativeCommands()
	}
	return m, nil
}

func (m Model) slashPaletteActive() bool {
	return m.ac.mode == acSlash && m.composerVisible() && m.modal == modalNone
}

func nativeModelChoices(catalog []openv2.CatalogModel) []modelChoice {
	choices := make([]modelChoice, 0, len(catalog))
	for _, model := range catalog {
		if !model.Enabled || model.ID == "" || model.ProviderID == "" {
			continue
		}
		choice := modelChoice{Provider: model.ProviderID, Model: model.ID, ContextLimit: int(model.Limit.Context)}
		for _, variant := range model.Variants {
			choice.Variants = append(choice.Variants, variant.ID)
		}
		slices.Sort(choice.Variants)
		choices = append(choices, choice)
	}
	slices.SortFunc(choices, func(a, b modelChoice) int {
		if provider := strings.Compare(a.Provider, b.Provider); provider != 0 {
			return provider
		}
		return strings.Compare(a.Model, b.Model)
	})
	return choices
}

func nativeAgentChoices(catalog []openv2.CatalogAgent) []agentItem {
	choices := make([]agentItem, 0, len(catalog))
	for _, agent := range catalog {
		if !agent.Hidden && agent.ID != "" {
			choices = append(choices, agentItem{name: agent.ID, mode: agent.Mode, desc: agent.Description})
		}
	}
	return choices
}
