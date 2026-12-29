package serverv2

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/mcp"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/session"
)

type automationPermissionKey struct{}

type automationPermission struct {
	owner   session.ReadRow
	actions []string
}

func sameSessionOwner(current, owner session.ReadRow) bool {
	return current.ID == owner.ID && current.ProjectID == owner.ProjectID && current.Directory == owner.Directory &&
		current.Slug == owner.Slug && current.Time.Created == owner.Time.Created &&
		current.HasAgent == owner.HasAgent && current.Agent == owner.Agent
}

// authorizeUnattended substitutes the approved catch-all grants while keeping
// both the current managed policy and the current resource-specific rules.
func (permissions *permissionRuntime) authorizeUnattended(ctx context.Context, sessionID string, input permissionInput,
	unattended automationPermission,
) (permissionDecision, error) {
	owner, err := permissions.session(ctx, sessionID)
	if err != nil {
		return permissionDecision{}, err
	}
	if !sameSessionOwner(owner, unattended.owner) {
		return permissionDecision{}, errors.New("the session that authorized this automation's tools changed")
	}
	policy, grants, err := permissions.configured(ctx, owner, nil)
	if err != nil {
		return permissionDecision{}, err
	}
	evaluation := policy.evaluateBase(input, grants)
	if len(permissions.hooks(owner.Directory)) != 0 {
		input.Agent = nil
		state, unlock, err := permissions.lockEvaluation(ctx, sessionID, input)
		if err != nil {
			return permissionDecision{}, err
		}
		defer unlock()
		if !sameSessionOwner(state.row, unattended.owner) {
			return permissionDecision{}, errors.New("the session that authorized this automation's tools changed")
		}
		policy, evaluation = state.policy, state.evaluation
	}
	decision, _, required := evaluation.settle()
	if decision.Effect != permissionAsk {
		return decision, nil
	}
	if !required && slices.Contains(unattended.actions, input.Action) {
		scoped := append([]permissionRule{{input.Action, "*", permissionAllow}}, policy.scopedRules(input.Action)...)
		allowed := true
		for _, resource := range input.Resources {
			allowed = allowed && permissionRuleEffect(scoped, input.Action, resource) == permissionAllow
		}
		if allowed {
			return permissionDecision{Effect: permissionAllow}, nil
		}
	}
	return permissionDecision{Effect: permissionDeny,
		Message: "Permission " + input.Action + " needs approval, and nobody is present to give it"}, nil
}

type automationTools struct {
	definitions  []llm.ToolDefinition
	actions      []string
	unavailable  string
	full         bool
	machinePaths bool
	scope        *mcpLocation
	mcp          map[string]mcp.CodeModeToolDef
}

func (service *automationRuntime) automationTools(ctx context.Context, row automationRow, scan pluginbridge.CodeModeScan) (automationTools, error) {
	selected := automationTools{actions: append([]string{"execute"}, scan.FilePermissions...)}
	if slices.Contains(scan.Globals, "fetch") {
		selected.actions = append(selected.actions, "webfetch")
	}
	names := scan.Tools
	entries, err := service.inbox.writer.config.v2Loader().Entries(row.Directory)
	if err != nil {
		return selected, err
	}
	selected.full = experimentalFlag(entries, "full_codemode")
	selected.machinePaths = experimentalFlag(entries, "machines")
	if len(names) == 0 {
		return selected, nil
	}
	tools := service.prompts.tools
	var available []llm.ToolDefinition
	if tools.shells != nil && selected.full {
		available = nativeToolDefinitions()
	}
	if tools.mcp != nil && slices.ContainsFunc(names, func(name string) bool { return strings.Contains(name, ".") }) {
		scope, err := tools.mcp.forStep(ctx, row.Directory)
		if err != nil {
			return selected, err
		}
		selected.scope = scope
		if scope != nil {
			selected.mcp = make(map[string]mcp.CodeModeToolDef)
			for _, tool := range scope.manager.CodeModeTools(ctx) {
				selected.mcp[tool.Path] = tool
			}
		}
	}
	for _, name := range names {
		if tool, ok := selected.mcp[name]; ok {
			selected.definitions = append(selected.definitions, llm.ToolDefinition{
				Name: tool.Path, Description: tool.Description, InputSchema: tool.InputSchema,
			})
			selected.actions = append(selected.actions, tool.Name)
			continue
		}
		index := slices.IndexFunc(available, func(tool llm.ToolDefinition) bool { return tool.Name == name })
		if index < 0 {
			selected.unavailable = name
			return selected, nil
		}
		definition := available[index]
		permission := name
		switch name {
		case "write":
			permission = "edit"
		case "shell":
			properties, _ := definition.InputSchema["properties"].(map[string]any)
			delete(properties, "timeout")
			delete(properties, "background")
			definition.Description = "Run a shell command in the workspace until it exits."
		}
		selected.definitions = append(selected.definitions, definition)
		if !slices.Contains(selected.actions, permission) {
			selected.actions = append(selected.actions, permission)
		}
	}
	return selected, nil
}

// HTTP creation cannot wait on an interactive session approval.
func (service *automationRuntime) authorizeAutomationTools(ctx context.Context, owner session.ReadRow, actions []string) error {
	policy, _, err := service.permissions.configured(ctx, owner, nil)
	if err != nil {
		return err
	}
	for _, action := range actions {
		request := permissionInput{Action: action, Resources: []string{"*"}}
		for _, rule := range policy.scopedRules(action) {
			if rule.Effect == permissionAsk && !slices.Contains(request.Resources, rule.Resource) {
				request.Resources = append(request.Resources, rule.Resource)
			}
		}
		decision, _, _, err := service.permissions.evaluate(ctx, owner, request)
		if err != nil {
			return err
		}
		if decision.Effect != permissionAllow {
			return automationFault{http.StatusForbidden, automationCodeDenied(action, decision), ""}
		}
	}
	return nil
}

func (service *automationRuntime) automationToolRunner(run context.Context, row automationRow, owner session.ReadRow, now int64, selected automationTools,
) func(context.Context, pluginbridge.CodeModeCall) (any, error) {
	// Commit the run boundary before the first host effect. The SQLite row
	// remains marked if the response was lost or the listener died mid-script.
	claim := sync.OnceValue(func() error {
		row.CodeInFlight, row.retry = true, &now
		return service.save(service.ctx, row)
	})
	api := codeModeAPI{handler: service.prompts.tools.codeModeAPI, run: run}
	return func(ctx context.Context, call pluginbridge.CodeModeCall) (any, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		turn := promptExecution{runtime: service.prompts, row: owner, automation: ctx}
		agent := owner.Agent
		if agent == "" {
			agent = "build"
		}
		span := assistantSpan{ID: call.Key, Name: call.Name, State: &assistantToolState{Status: "running", Input: call.Input}}
		messageID := row.messageID(row.RunCount + 1)
		if call.Extension == "fetch" {
			if call.Name != "authorize" {
				return api.access(ctx, call)
			}
			request, err := turn.runtime.tools.authorizeCodeModeFetch(ctx, turn, messageID, agent, call)
			if err == nil && request.mutating {
				err = claim()
			}
			if err != nil || request.internalPath == "" {
				return nil, err
			}
			return api.open(ctx, request, turn.directory())
		}
		if call.Extension == "" || slices.Contains([]string{"write", "append", "remove"}, call.Name) {
			if err := claim(); err != nil {
				return nil, err
			}
		}
		if call.Extension == "file" {
			return turn.runtime.tools.runCodeModeFile(ctx, turn, messageID, agent, call, selected.machinePaths)
		}
		if tool, ok := selected.mcp[call.Name]; ok {
			span.Name = tool.Name
			value, _, err := codeModeMCPOutput(ctx, turn, selected.scope, messageID, agent, &span, tool)
			return value, err
		}
		start := time.Now()
		content, metadata, err := turn.runtime.tools.execute(ctx, turn, nil, messageID, agent, &span)
		if err != nil {
			return nil, err
		}
		value, _ := codeModeToolOutput(call.Name, content, metadata, time.Since(start))
		return value, nil
	}
}

func (service *automationRuntime) interruptAutomationCode(ctx context.Context, row *automationRow, now int64) error {
	row.CodeInFlight = false
	return service.pauseFailed(ctx, row, now, "Automation stopped while a tool call might have been running")
}

// A script's tools are selected again from the current location catalog.
func scanAutomationCode(ctx context.Context, host *pluginbridge.V2Host, code string) (pluginbridge.CodeModeScan, error) {
	scan, err := host.ScanCodeMode(ctx, code)
	if err != nil {
		return scan, err
	}
	if scan.Error != nil {
		return scan, automationInvalid(scan.Error.Message)
	}
	for _, name := range scan.Tools {
		switch name {
		case "automation.create", "automation.pause", "automation.resume", "automation.delete", "opencode.session.move":
			return scan, automationInvalid("Tool " + name + " cannot be used inside an automation")
		}
	}
	if slices.ContainsFunc(scan.Globals, func(name string) bool { return name != "Bun" && name != "fetch" }) ||
		slices.ContainsFunc(scan.Modules, func(name string) bool { return name != "bun" }) {
		return scan, automationInvalid("Code Mode global or module is unavailable in automations")
	}
	return scan, nil
}
