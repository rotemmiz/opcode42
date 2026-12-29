package serverv2

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

type effectPromptTool struct {
	pluginbridge.V2EffectTool
	plugin   *pluginbridge.V2Plugin
	revision int64
}

type effectPromptTools struct {
	direct     map[string]effectPromptTool
	namespaces map[string]string
}

func (step *promptStep) prepareToolPolicy(ctx context.Context, agent string, request *llm.Request) error {
	step.effectTools = effectPromptTools{}
	runtime := step.turn.runtime
	if runtime.tools.permissions == nil {
		return nil
	}
	plugins, err := runtime.plugins.load(ctx, step.turn.directory())
	if err != nil {
		return err
	}
	for _, plugin := range plugins {
		catalog, err := plugin.EffectTools(ctx)
		if err != nil {
			return err
		}
		if len(catalog.Tools) == 0 {
			continue
		}
		if step.effectTools.direct == nil {
			step.effectTools.direct = make(map[string]effectPromptTool)
			step.effectTools.namespaces = make(map[string]string)
		}
		maps.Copy(step.effectTools.namespaces, catalog.Namespaces)
		for _, tool := range catalog.Tools {
			step.effectTools.direct[tool.Name] = effectPromptTool{tool, plugin, catalog.Revision}
		}
	}
	nativePolicy := func(tool llm.ToolDefinition) bool {
		return isSearchTool(tool.Name) || tool.Name == questionToolName || tool.Name == skillToolName
	}
	if !slices.ContainsFunc(request.Tools, nativePolicy) && len(step.effectTools.direct) == 0 {
		return nil
	}
	turn := step.turn
	row, err := runtime.writer.sessions.GetV2(ctx, turn.row.ID)
	if err != nil {
		return err
	}
	if !sameSessionOwner(row, turn.row) {
		return context.Canceled
	}
	turn.row = row
	policy, err := effectToolPolicy(turn, &agent)
	if err != nil {
		return err
	}
	request.Tools = slices.DeleteFunc(request.Tools, func(tool llm.ToolDefinition) bool {
		return nativePolicy(tool) && policy.effectToolDenied(tool.Name)
	})
	if slices.ContainsFunc(request.Tools, func(tool llm.ToolDefinition) bool { return tool.Name == skillToolName }) {
		if err := step.describeAvailableSkills(ctx, request, policy); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(step.effectTools.direct)) {
		tool := step.effectTools.direct[name]
		if policy.effectToolDenied(tool.Permission) || slices.ContainsFunc(request.Tools, func(definition llm.ToolDefinition) bool {
			return definition.Name == name
		}) {
			delete(step.effectTools.direct, name)
			continue
		}
		tool.Direct.Name = name
		request.Tools = append(request.Tools, tool.Direct)
	}
	return nil
}

func effectToolPolicy(turn promptExecution, agent *string) (configuredPermission, error) {
	writer := turn.runtime.writer
	directory := resolveLocationPath(writer.cwd, turn.directory())
	policy, err := writer.config.agentPermission(directory, turn.row, agent)
	if !errors.Is(err, errAgentProjectionUnavailable) {
		return policy, err
	}
	if err := writer.config.refreshAgentSnapshot(directory, false); err != nil {
		return configuredPermission{}, err
	}
	return writer.config.agentPermission(directory, turn.row, agent)
}

// Like stock, keep tools reachable if a narrower rule can allow some resource.
// The tool's executor still owns the permission checks for its exact resources.
func (policy configuredPermission) effectToolDenied(action string) bool {
	if effectActionDenied(policy.rules, action) || effectActionDenied(policy.configuredRules, action) {
		return true
	}
	for _, rule := range slices.Backward(policy.policies) {
		if rule.Action != "tool.use" {
			continue
		}
		prefix, resource, scoped := strings.Cut(rule.Resource, ":")
		if rule.Resource == "*" || scoped && permissionMatches(action, prefix, permissionIgnoresCase(action, "")) {
			if !scoped || resource != "" && strings.Trim(resource, "*") == "" {
				return rule.Effect == permissionDeny
			}
			if rule.Effect != permissionDeny {
				return false
			}
		}
	}
	return false
}

func effectActionDenied(rules []permissionRule, action string) bool {
	for _, rule := range slices.Backward(rules) {
		if !permissionMatches(action, rule.Action, permissionIgnoresCase(action, "")) {
			continue
		}
		if rule.Resource != "" && strings.Trim(rule.Resource, "*") == "" {
			return rule.Effect == permissionDeny
		}
		if rule.Effect != permissionDeny {
			return false
		}
	}
	return false
}

func (tool effectPromptTool) execute(ctx context.Context, turn promptExecution,
	messageID, agent string, span *assistantSpan, codemode bool,
) (pluginbridge.V2EffectToolResult, error) {
	var result pluginbridge.V2EffectToolResult
	writer := turn.runtime.writer
	unlock := writer.lockMutations()
	current := turn.current()
	row, err := writer.sessions.GetV2(ctx, turn.row.ID)
	unlock()
	if err != nil {
		return result, err
	}
	if !current || !sameSessionOwner(row, turn.row) {
		return result, context.Canceled
	}
	turn.row = row
	policy, err := effectToolPolicy(turn, &agent)
	if err != nil {
		return result, err
	}
	if policy.effectToolDenied(tool.Permission) {
		return result, shellToolFault("Tool %q is unavailable", span.Name)
	}
	result, err = tool.plugin.CallEffectTool(ctx, tool.Name, tool.revision, span.State.Input, pluginbridge.V2EffectToolContext{
		SessionID: row.ID, Agent: agent, MessageID: messageID, ID: span.ID, CodeMode: codemode,
	})
	if err != nil && ctx.Err() == nil {
		return result, promptFault{Type: "tool.execution", Message: err.Error()}
	}
	return result, err
}
