package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

func subagentToolDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: "subagent",
		Description: "Start an agent in a child session. The call returns immediately. Its result arrives as a background notice. " +
			"Provide a self-contained prompt for a new child, or its sessionID to send a follow-up.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":       map[string]any{"type": "string", "description": "Subagent ID, such as explore or general"},
				"description": map[string]any{"type": "string", "description": "A short label for the task"},
				"prompt":      map[string]any{"type": "string", "description": "The task for the child agent"},
				"model":       map[string]any{"type": "string", "description": "User-requested chat model as providerID/modelID or providerID/modelID#variant"},
				"sessionID":   map[string]any{"type": "string", "description": "Existing direct child to follow up"},
			},
			"required": []string{"agent", "description", "prompt"}, "additionalProperties": false,
		},
	}
}

type subagentInput struct {
	Agent       string  `json:"agent"`
	Description *string `json:"description"`
	Prompt      *string `json:"prompt"`
	Model       string  `json:"model"`
	SessionID   string  `json:"sessionID"`
}

func (tools *promptTools) runSubagent(ctx context.Context, turn promptExecution, messageID, caller string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	var input subagentInput
	if err := json.Unmarshal(span.State.Input, &input); err != nil || input.Agent == "" || input.Description == nil || input.Prompt == nil {
		return nil, nil, subagentFault("Subagent requires an agent, description, and prompt")
	}
	runtime := turn.runtime
	directory := turn.directory()
	cfg, err := runtime.writer.config.v2Loader().Load(directory)
	if err != nil {
		return nil, nil, err
	}
	if err := runtime.checkSubagentDepth(ctx, turn.row, cfg); err != nil {
		return nil, nil, err
	}
	profile, entry, err := v2provider.SelectAgent(directory, input.Agent, cfg)
	if err != nil {
		return nil, nil, subagentFault("Unknown agent: %s", input.Agent)
	}
	mode, _ := entry["mode"].(string)
	if mode == "primary" || mode == "" && profile.Mode == "primary" {
		return nil, nil, subagentFault("Agent %s cannot run as a subagent", input.Agent)
	}
	resources := []string{input.Agent}
	source := &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}
	decision, err := tools.permissions.authorize(ctx, turn.row.ID, permissionInput{
		Action: "subagent", Resources: resources, Save: &resources, Source: source, Agent: &caller,
	})
	if err != nil {
		return nil, nil, err
	}
	if decision.Effect != permissionAllow {
		return nil, nil, subagentFault("Subagent denied: %s", input.Agent)
	}
	model, valid := commandModel(input.Model)
	if !valid {
		return nil, nil, subagentFault("Invalid model %q. Use providerID/modelID or providerID/modelID#variant.", input.Model)
	}
	if model != nil {
		if err := runtime.checkSubagentModel(ctx, directory, input.Agent, cfg, *model); err != nil {
			return nil, nil, err
		}
	}
	childID := input.SessionID
	text := *input.Prompt
	var existing *session.ReadRow
	if childID == "" {
		childID = id.Descending(id.Session)
		text = "You are a subagent spawned by another session.\n" + text
	} else {
		child, err := runtime.writer.sessions.GetV2(ctx, childID)
		if errors.Is(err, session.ErrNotFound) {
			return nil, nil, subagentFault("Subagent session not found: %s", childID)
		}
		if err != nil {
			return nil, nil, err
		}
		if child.ParentID != turn.row.ID {
			return nil, nil, subagentFault("Session %s is not a child of the current session", childID)
		}
		existing = &child
	}
	if model == nil && (existing == nil || existing.Agent != input.Agent) {
		if configured := v2provider.AgentModel(profile, entry); configured != nil {
			model = &session.V2ModelRef{ProviderID: configured["providerID"], ID: configured["id"]}
			if variant := configured["variant"]; variant != "" {
				model.Variant = &variant
			}
		}
		if model == nil && existing == nil && turn.row.HasModel {
			model = &session.V2ModelRef{ProviderID: turn.row.ProviderID, ID: turn.row.ModelID}
			if turn.row.Native != nil {
				model.Variant = turn.row.Native.Variant
			}
		}
	}
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UnixMilli()
	launch := session.V2SubagentLaunch{
		Parent: turn.row, Existing: existing, Model: model, Agent: input.Agent,
		Item: session.InboxItem{
			ID: id.Ascending(id.Message), SessionID: childID, Type: "user", Delivery: inboxSteer,
			Time: session.InboxTime{Created: now}, Payload: payload,
		},
		Job: session.V2SubagentJob{
			ReceiptID: id.Ascending(id.Message), ChildID: childID, ParentID: turn.row.ID,
			Agent: agentDisplayName(profile, entry), Description: *input.Description, Started: now,
		},
	}
	metadata := map[string]any{"sessionID": childID, "status": "running"}
	if err := turn.launchSubagent(ctx, launch, messageID, span, metadata); err != nil {
		return nil, nil, err
	}
	output := fmt.Sprintf("The subagent is working in the background (sessionID: %s). You will receive a <background-result kind=\"subagent\"> message when it goes idle, and again after each later round of work.\n"+
		"Continue with non-overlapping work while it runs. Call subagent again with this sessionID to send follow-up instructions.", childID)
	content, err := shellTextContent([]string{output})
	return content, metadata, err
}

func (turn promptExecution) launchSubagent(ctx context.Context, launch session.V2SubagentLaunch, messageID string,
	span *assistantSpan, metadata map[string]any,
) error {
	runtime := turn.runtime
	writer := runtime.writer
	if err := turn.prepareSubagentPrompt(ctx, &launch, messageID, span, metadata); err != nil {
		return err
	}
	unlock, err := turn.lockSubagentAdmission(ctx, launch.Job.ChildID)
	if err != nil {
		return err
	}
	defer unlock()
	inbox := promptInbox{writer: writer}
	if launch.Prepared {
		ctx = writer.mediaContext(ctx, inbox.sessionDirectory(*launch.Existing))
	}
	admission, err := writer.sessions.LaunchV2Subagent(ctx, launch)
	if err != nil {
		return err
	}
	if admission.ChildCreated {
		writer.publishSessionCreated(admission.Child)
	}
	writer.publishMutations(admission.Events)
	if !launch.Prepared {
		turn.publishSubagentProgress(messageID, span, metadata)
	}
	inbox.publishAdmission(inbox.sessionDirectory(admission.Child), launch.Item, admission.InboxSeq)
	if admission.JobStarted {
		runtime.publishJob(subagentJobInfo(admission.Job), "")
	}
	runtime.wake(admission.Child.ID)
	return nil
}

// A hook can get and update the actual child. Publish its committed
// session first, then release the lock before crossing the plugin bridge.
// With no registered hook the original single launch transaction is used.
func (turn promptExecution) prepareSubagentPrompt(ctx context.Context, launch *session.V2SubagentLaunch, messageID string,
	span *assistantSpan, metadata map[string]any,
) error {
	runtime := turn.runtime
	writer := runtime.writer
	inbox := promptInbox{writer: writer, plugins: runtime.plugins}
	directory := turn.directory()
	if launch.Existing != nil {
		directory = inbox.sessionDirectory(*launch.Existing)
	}
	hooks, err := runtime.plugins.sessionHooks(ctx, directory)
	if err != nil || !hooks.has(pluginbridge.V2PromptHook) {
		return err
	}
	unlock, err := turn.lockSubagentAdmission(ctx, launch.Job.ChildID)
	if err != nil {
		return err
	}
	ready, err := writer.sessions.PrepareV2Subagent(ctx, *launch)
	if err == nil {
		if ready.ChildCreated {
			writer.publishSessionCreated(ready.Child)
		}
		writer.publishMutations(ready.Events)
		turn.publishSubagentProgress(messageID, span, metadata)
	}
	unlock()
	if err != nil {
		return err
	}
	// A switch or move racing the lookup cannot use another location's hooks.
	if inbox.sessionDirectory(ready.Child) != directory {
		return session.ErrNotFound
	}
	var payload map[string]any
	if err := json.Unmarshal(launch.Item.Payload, &payload); err != nil {
		return err
	}
	payload, err = invokePromptHook(ctx, hooks, &launch.Item, payload)
	if err != nil {
		return err
	}
	if invalid := inbox.preparePayload(ctx, directory, payload); invalid != nil {
		return errors.New(invalid.Message)
	}
	launch.Item.Payload, err = json.Marshal(payload)
	if err != nil {
		return err
	}
	launch.Prepared, launch.Existing = true, &ready.Child
	now := time.Now().UnixMilli()
	launch.Job.Started, launch.Item.Time.Created = now, now
	return nil
}

func (turn promptExecution) publishSubagentProgress(messageID string, span *assistantSpan, metadata map[string]any) {
	span.State.Metadata = &metadata
	turn.runtime.writer.events.publishVolatile("session.tool.progress", turn.directory(), map[string]any{
		"sessionID": turn.row.ID, "assistantMessageID": messageID, "id": span.ID, "metadata": metadata,
	})
}

func (turn promptExecution) lockSubagentAdmission(ctx context.Context, childID string) (func(), error) {
	runtime := turn.runtime
	for {
		unlock := runtime.writer.lockMutations()
		if !turn.current() {
			unlock()
			return nil, session.ErrNotFound
		}
		if err := ctx.Err(); err != nil {
			unlock()
			return nil, err
		}
		runtime.mu.Lock()
		current := runtime.runs[childID]
		settling := current != nil && !current.active
		runtime.mu.Unlock()
		if !settling {
			return unlock, nil
		}
		// Admit after settlement so a follow-up obtains its own job receipt.
		unlock()
		select {
		case <-current.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (runtime *promptRuntime) checkSubagentDepth(ctx context.Context, parent session.ReadRow, cfg map[string]any) error {
	limit := 1
	if experiment, ok := cfg["experimental"].(map[string]any); ok {
		if value, ok := experiment["subagent_depth"].(float64); ok {
			limit = int(value)
		}
	}
	for range limit {
		if parent.ParentID == "" {
			return nil
		}
		var err error
		parent, err = runtime.writer.sessions.GetV2(ctx, parent.ParentID)
		if err != nil {
			return err
		}
	}
	return subagentFault("Subagent depth limit reached (%d). Increase \"experimental.subagent_depth\" to allow nested subagents.", limit)
}

func (runtime *promptRuntime) checkSubagentModel(ctx context.Context, directory, agent string, cfg map[string]any, ref session.V2ModelRef) error {
	if provider, ok := runtime.resolver.(interface {
		Inventory(context.Context, map[string]any) (v2provider.Inventory, error)
	}); ok {
		inventory, err := provider.Inventory(ctx, cfg)
		if err != nil {
			return err
		}
		for _, row := range inventory.Models {
			if row["providerID"] != ref.ProviderID || row["id"] != ref.ID || row["enabled"] == false {
				continue
			}
			if kind, _ := row["type"].(string); kind != "" && kind != "chat" {
				return subagentFault("Model %q is a %s model; subagents need a chat model.", ref.ProviderID+"/"+ref.ID, kind)
			}
			if ref.Variant != nil {
				variants, _ := row["variants"].([]map[string]any)
				if !slices.ContainsFunc(variants, func(v map[string]any) bool { return v["id"] == *ref.Variant }) {
					return subagentFault("Variant %q is unavailable for %s/%s", *ref.Variant, ref.ProviderID, ref.ID)
				}
			}
			return nil
		}
		return subagentFault("Model %q is not available. Use the models tool to see what is available.", ref.ProviderID+"/"+ref.ID)
	}
	variant := ""
	if ref.Variant != nil {
		variant = *ref.Variant
	}
	_, err := runtime.resolver.Resolve(ctx, directory, agent, ref.ProviderID, ref.ID, variant)
	return err
}

func subagentFault(format string, args ...any) promptFault {
	return promptFault{Type: "tool.execution", Message: fmt.Sprintf(format, args...)}
}
