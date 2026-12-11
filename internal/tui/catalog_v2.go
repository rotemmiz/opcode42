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

type nativeCommandsMsg struct {
	client   *openv2.Client
	location string
	commands []openv2.Command
}

func (m Model) requestModels() tea.Cmd {
	if !m.nativeMode {
		return loadProvidersCmd(m.ctx, m.client)
	}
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
	if !m.nativeMode {
		return loadAgentsCmd(m.ctx, m.client)
	}
	if m.native == nil || m.serverVersion == "" {
		return nil
	}
	location := m.promptDirectory()
	return func() tea.Msg {
		agents, err := m.native.Agents(m.ctx, location)
		return nativeAgentsMsg{client: m.native, location: location, agents: agents, err: err}
	}
}

func (m Model) requestNativeCommands() tea.Cmd {
	if m.native == nil || m.serverVersion == "" {
		return nil
	}
	location := m.promptDirectory()
	return func() tea.Msg {
		commands, _ := m.native.Commands(m.ctx, location)
		return nativeCommandsMsg{client: m.native, location: location, commands: commands}
	}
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
