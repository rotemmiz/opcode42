package serverv2

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
)

type v2Command struct {
	resource.Command
	description *string
}

type v2CommandInfo struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

func (routes catalogRoutes) commands(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := routes.location(w, r)
	if !ok {
		return
	}
	commands, err := loadV2Commands(directory, routes.config.v2Loader())
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	items := make([]v2CommandInfo, 0, len(commands))
	for _, command := range commands {
		items = append(items, v2CommandInfo{command.Name, command.description})
	}
	if plugins := routes.plugins; plugins != nil && plugins.host != nil {
		scope, err := plugins.config.location(directory)
		if err == nil {
			err = plugins.start(directory, scope)
		}
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		for _, plugin := range plugins.host.Current(directory) {
			methods := plugin.Methods()
			for _, method := range slices.Sorted(maps.Keys(methods)) {
				name, ok := strings.CutPrefix(method, "command.")
				if !ok {
					continue
				}
				entry := v2CommandInfo{Name: name}
				if err := json.Unmarshal(methods[method], &entry); err != nil {
					continue
				}
				index := slices.IndexFunc(items, func(item v2CommandInfo) bool { return item.Name == name })
				if index < 0 {
					items = append(items, entry)
				} else {
					items[index] = entry
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, items})
}

func loadV2Commands(directory string, loader config.V2Loader) ([]v2Command, error) {
	documents, err := loader.Documents(directory)
	if err != nil {
		return nil, err
	}
	commands := []v2Command{}
	indices := map[string]int{}
	add := func(command resource.Command, description *string) {
		entry := v2Command{command, description}
		if index, exists := indices[command.Name]; exists {
			commands[index] = entry
			return
		}
		indices[command.Name] = len(commands)
		commands = append(commands, entry)
	}
	for _, builtin := range []resource.Command{
		{Name: "init", Description: "guided AGENTS.md setup"},
		{Name: "review", Description: "review changes [commit|branch|pr], defaults to uncommitted"},
		{Name: "goal", Description: "keep working until an objective is met [pause|resume|clear]"},
		{Name: "automation", Description: "create an automation, or list, pause, resume and delete this project's automations"},
	} {
		add(builtin, &builtin.Description)
	}
	for _, command := range resource.LoadCommands(directory, nil) {
		var description *string
		if command.Description != "" {
			description = &command.Description
		}
		add(command, description)
	}
	for _, definition := range configuredV2Commands(documents) {
		add(definition.Command, definition.description)
	}
	return commands, nil
}

func configuredV2Commands(documents []map[string]any) []v2Command {
	layers := make([]map[string]any, 0, len(documents)*2)
	for _, document := range documents {
		for _, field := range []string{"command", "commands"} {
			if layer, ok := document[field].(map[string]any); ok {
				layers = append(layers, map[string]any{"commands": layer})
			}
		}
	}
	merged, _ := config.MergeDocuments(layers)["commands"].(map[string]any)
	commands := make([]v2Command, 0, len(merged))
	for _, name := range slices.Sorted(maps.Keys(merged)) {
		fields, _ := merged[name].(map[string]any)
		template, ok := fields["template"].(string)
		if !ok {
			continue
		}
		command := resource.Command{Name: name, Source: "command", Template: template}
		command.Agent, _ = fields["agent"].(string)
		command.Model, _ = fields["model"].(string)
		if model, ok := fields["model"].(map[string]any); ok {
			provider, _ := model["providerID"].(string)
			name, _ := model["model"].(string)
			if provider != "" && name != "" {
				command.Model = provider + "/" + name
				if variant, _ := model["variant"].(string); variant != "" {
					command.Model += "#" + variant
				}
			}
		}
		if subagent, ok := fields["subagent"].(bool); ok {
			command.Subtask = subagent
		} else {
			command.Subtask, _ = fields["subtask"].(bool)
		}
		var description *string
		if value, ok := fields["description"].(string); ok {
			command.Description = value
			description = &value
		}
		commands = append(commands, v2Command{command, description})
	}
	return commands
}
