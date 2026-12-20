package serverv2

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/resource"
)

const skillToolName = "skill"

func skillToolDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        skillToolName,
		Description: "Load the instructions and resources for an available skill or a skill the user names explicitly.",
		InputSchema: map[string]any{
			"type": "object", "required": []string{"id"}, "additionalProperties": false,
			"properties": map[string]any{"id": map[string]any{
				"type": "string", "description": "The ID of an available skill or a skill explicitly referenced by the user",
			}},
		},
	}
}

func (step *promptStep) describeAvailableSkills(ctx context.Context, request *llm.Request, policy configuredPermission) error {
	writer := step.turn.runtime.writer
	directory := resolveLocationPath(writer.cwd, step.turn.directory())
	catalog, err := writer.config.sessionSkills(ctx, directory)
	if err != nil {
		return err
	}
	var listing strings.Builder
	rows := slices.Clone(catalog.snapshot.rows)
	slices.SortFunc(rows, func(a, b resource.V2Skill) int { return strings.Compare(a.ID, b.ID) })
	for _, skill := range rows {
		if skill.Description == nil || (skill.Autoinvoke != nil && !*skill.Autoinvoke) || !catalog.allows(skill.ID) {
			continue
		}
		input := permissionInput{Action: skillToolName, Resources: []string{skill.ID}}
		if policy.evaluateBase(input, nil).decision.Effect == permissionDeny {
			continue
		}
		if listing.Len() == 0 {
			listing.WriteString("<available_skills>\n")
		}
		fmt.Fprintf(&listing, "  <skill>\n    <id>%s</id>\n    <name>%s</name>\n    <description>%s</description>\n  </skill>\n",
			html.EscapeString(skill.ID), html.EscapeString(skill.Name), html.EscapeString(*skill.Description))
	}
	if listing.Len() != 0 {
		listing.WriteString("</available_skills>")
		request.SystemPrompts = append(request.SystemPrompts, listing.String())
	}
	return nil
}

func (tools *promptTools) loadPromptSkill(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	raw := span.State.Input
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, nil, invalidToolArgument(skillToolName, "id", "Expected Skill.ID", raw)
	}
	if _, present := fields["id"]; !present {
		return nil, nil, invalidToolArgument(skillToolName, "id", "Missing key", raw)
	}
	var id *string
	if err := json.Unmarshal(fields["id"], &id); err != nil || id == nil {
		return nil, nil, invalidToolArgument(skillToolName, "id", "Expected Skill.ID", raw)
	}
	writer := turn.runtime.writer
	directory := resolveLocationPath(writer.cwd, turn.directory())
	catalog, err := writer.config.sessionSkills(ctx, directory)
	if err != nil {
		return nil, nil, err
	}
	skill, invalid := writer.config.resolveSessionSkill(ctx, directory, &catalog, *id)
	if invalid != nil {
		return nil, nil, promptFault{Type: "unknown", Message: invalid.Message}
	}
	if skill.ID == "" {
		return nil, nil, shellToolFault("Unable to load skill %s", *id)
	}
	permission := permissionInput{Agent: &agent, Source: &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}}
	if err := tools.authorizeModelSkill(ctx, turn.row.ID, skill.ID, skill.remote.Version(), permission); err != nil {
		return nil, nil, err
	}
	text, invalid := writer.config.sessionSkillText(ctx, directory, skill)
	if invalid != nil {
		return nil, nil, promptFault{Type: "unknown", Message: invalid.Message}
	}
	metadata := map[string]any{"name": skill.Name, "directory": promptSkillDirectory(skill.V2Skill)}
	content, err := shellTextContent(tools.limitToolOutput(turn, text, metadata))
	return content, metadata, err
}

func (tools *promptTools) authorizeModelSkill(ctx context.Context, sessionID, id, version string, permission permissionInput) error {
	resources := []string{id}
	save := resources
	if version != "" {
		versioned := id + "@" + version
		resources = append(resources, versioned)
		save = []string{versioned}
	}
	permission.Action, permission.Resources, permission.Save = skillToolName, resources, &save
	return tools.assertModelPermission(ctx, sessionID, permission)
}

func (tools *promptTools) assertModelPermission(ctx context.Context, sessionID string, permission permissionInput) error {
	decision, err := tools.permissions.authorize(ctx, sessionID, permission)
	if err != nil || decision.Effect == permissionAllow {
		return err
	}
	message := decision.Message
	if message == "" {
		if decision.Declined {
			return errToolDeclined
		}
		message = "Permission denied: " + permission.Action
	}
	return promptFault{Type: "permission.rejected", Message: message}
}
