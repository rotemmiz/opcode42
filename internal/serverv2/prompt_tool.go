package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf16"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/session"
)

type promptToolCall struct {
	index int
	input []byte
	ended bool
}

func (step *promptStep) toolEvent(ctx context.Context, event llm.Event) error {
	if event.ID == "" {
		return fmt.Errorf("provider tool event %s has no call ID", event.Type)
	}
	call := step.findToolCall(event.ID)
	if call == nil {
		if event.Name == "" {
			return fmt.Errorf("provider tool event %s has no start for %s", event.Type, event.ID)
		}
		if err := step.startToolInput(ctx, event); err != nil {
			return err
		}
		call = &step.toolCalls[len(step.toolCalls)-1]
	}
	span := &step.assistant.Content[call.index]
	fields := map[string]any{"id": span.ID}
	now := time.Now().UnixMilli()
	switch event.Type {
	case llm.EventToolInputStart:
		return nil
	case llm.EventToolInputDelta:
		if call.ended {
			return fmt.Errorf("provider sent arguments after tool input %s finished", event.ID)
		}
		call.input = append(call.input, event.Delta...)
		fields["delta"] = event.Delta
		return step.emitToolEvent("session.tool.input.delta", fields)
	case llm.EventToolInputEnd:
		return step.endToolInput(ctx, call)
	case llm.EventToolCall:
		if span.State.Status != "streaming" {
			return fmt.Errorf("provider duplicated tool call %s", event.ID)
		}
		input := event.Input
		if input == nil {
			input = map[string]any{}
		}
		encoded, err := json.Marshal(input)
		if err != nil {
			return err
		}
		if !call.ended {
			if len(call.input) == 0 {
				call.input = encoded
			}
			if err := step.endToolInput(ctx, call); err != nil {
				return err
			}
		}
		span.Time.Ran = &now
		span.State = &assistantToolState{Status: "running", Input: encoded, Metadata: new(map[string]any{})}
		fields["input"], fields["executed"] = input, false
		return step.project(ctx, "session.tool.called", now, fields)
	default:
		return nil
	}
}

func (step *promptStep) findToolCall(id string) *promptToolCall {
	for i := range step.toolCalls {
		if step.assistant.Content[step.toolCalls[i].index].ID == id {
			return &step.toolCalls[i]
		}
	}
	return nil
}

func (step *promptStep) startToolInput(ctx context.Context, event llm.Event) error {
	if err := step.endSpan(ctx); err != nil {
		return err
	}
	if err := step.firstToken(ctx); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	step.toolCalls = append(step.toolCalls, promptToolCall{index: len(step.assistant.Content)})
	step.assistant.Content = append(step.assistant.Content, assistantSpan{
		Type: "tool", ID: event.ID, Name: event.Name, Executed: new(false),
		Time:  &assistantSpanTime{Created: now},
		State: &assistantToolState{Status: "streaming", Input: json.RawMessage(`""`)},
	})
	return step.project(ctx, "session.tool.input.started", now, map[string]any{"id": event.ID, "name": event.Name})
}

func (step *promptStep) endToolInput(ctx context.Context, call *promptToolCall) error {
	if call.ended {
		return nil
	}
	span := &step.assistant.Content[call.index]
	text := string(call.input)
	raw, err := json.Marshal(text)
	if err != nil {
		return err
	}
	call.ended = true
	span.State.Input = raw
	return step.project(ctx, "session.tool.input.ended", time.Now().UnixMilli(), map[string]any{"id": span.ID, "text": text})
}

func (step *promptStep) emitToolEvent(kind string, fields map[string]any) error {
	writer := step.turn.runtime.writer
	defer writer.lockMutations()()
	if !step.turn.current() {
		return session.ErrNotFound
	}
	fields["sessionID"], fields["assistantMessageID"] = step.turn.row.ID, step.assistant.ID
	writer.events.publishVolatile(kind, step.turn.directory(), fields)
	return nil
}

var errToolDeclined = promptFault{Type: "aborted", Message: "The user declined this tool call"}

func (step *promptStep) runTools(ctx context.Context, agent, finish string) error {
	for _, call := range step.toolCalls {
		span := &step.assistant.Content[call.index]
		if finish == "length" {
			var args map[string]any
			if json.Unmarshal(call.input, &args) != nil || args == nil || span.State.Status == "streaming" {
				if err := step.failTool(ctx, span, truncatedToolInput(call.input)); err != nil {
					return err
				}
				continue
			}
		}
		if span.State.Status != "running" {
			return fmt.Errorf("provider did not complete tool call %s", span.ID)
		}
		content, metadata, err := step.executeTool(ctx, agent, span)
		if errors.Is(err, errShellHandoff) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if errors.Is(err, errQuestionDismissed) || errors.Is(err, errToolDeclined) {
				if err := step.failTool(ctx, span, err); err != nil {
					return err
				}
				return context.Canceled
			}
			if errors.Is(err, locationInteractionCancelled) {
				if err := step.failUnfinishedTools(ctx, locationInteractionCancelled); err != nil {
					return err
				}
				return locationInteractionCancelled
			}
			if err := step.failTool(ctx, span, err); err != nil {
				return err
			}
			continue
		}
		if err := step.completeTool(ctx, span, content, metadata); err != nil {
			return err
		}
	}
	return nil
}

func invalidToolArgument(action, name, reason string, raw json.RawMessage) error {
	var formatted bytes.Buffer
	_ = json.Indent(&formatted, raw, "", "  ")
	return shellToolFault("Invalid arguments for tool %q:\n- %s: %s\n\nArguments provided:\n%s\n\nUpdate the arguments and call the tool again.",
		action, name, reason, formatted.String())
}

func truncatedToolInput(raw []byte) promptFault {
	message := "The tool call was not executed because the output token limit (stop reason: length) was reached before you could complete the arguments. Break large payloads into smaller tool calls and reissue the call with complete arguments."
	if len(raw) != 0 {
		const maxExcerpt = 2048
		length, excerptLength, end := 0, 0, len(raw)
		for i, r := range string(raw) {
			units := utf16.RuneLen(r)
			if end == len(raw) && length+units > maxExcerpt {
				end, excerptLength = i, length
			}
			length += units
		}
		if end == len(raw) {
			excerptLength = length
		}
		message += fmt.Sprintf("\n\nInput excerpt (first %d of %d characters):\n%s", excerptLength, length, raw[:end])
		if end < len(raw) {
			message += "\n[truncated]"
		}
	}
	return promptFault{Type: "tool.input-incomplete", Message: message}
}

func (step *promptStep) executeTool(ctx context.Context, agent string, span *assistantSpan) ([]json.RawMessage, map[string]any, error) {
	if step.codeTools != nil && span.Name == "execute" {
		return step.executeCodeMode(ctx, agent, span)
	}
	if step.codeTools != nil && step.codeTools.full && isSearchTool(span.Name) {
		return nil, nil, shellToolFault("Tool is not available for this request: %s", span.Name)
	}
	if tool, ok := step.effectTools.direct[span.Name]; ok {
		result, err := tool.execute(ctx, step.turn, step.assistant.ID, agent, span, false)
		return result.Content, result.Metadata, err
	}
	return step.turn.runtime.tools.execute(ctx, step.turn, step.mcp, step.assistant.ID, agent, span)
}

func (step *promptStep) completeTool(ctx context.Context, span *assistantSpan, content []json.RawMessage, metadata map[string]any) error {
	now := time.Now().UnixMilli()
	span.Time.Completed = &now
	span.State.Status, span.State.Content, span.State.Metadata = "completed", content, &metadata
	executed := span.Executed != nil && *span.Executed
	return step.project(ctx, "session.tool.success", now, map[string]any{
		"id": span.ID, "content": content, "metadata": metadata, "executed": executed,
	})
}

func (step *promptStep) failTool(ctx context.Context, span *assistantSpan, cause error) error {
	now := time.Now().UnixMilli()
	fault := promptFailure(cause)
	if span.State.Status == "streaming" {
		span.State.Input = json.RawMessage(`{}`)
	}
	if span.Time == nil {
		span.Time = &assistantSpanTime{Created: now}
	}
	span.Time.Completed = &now
	span.State.Status, span.State.Error = "error", &fault
	fields := map[string]any{"id": span.ID, "error": fault, "executed": false}
	if errors.Is(cause, errShellJobCancelled) && span.State.Metadata != nil {
		fields["metadata"] = *span.State.Metadata
	} else {
		span.State.Metadata = nil
	}
	return step.project(ctx, "session.tool.failed", now, fields)
}

func (step *promptStep) failUnfinishedTools(ctx context.Context, cause error) error {
	for i := range step.assistant.Content {
		span := &step.assistant.Content[i]
		if span.Type != "tool" || span.State == nil || (span.State.Status != "streaming" && span.State.Status != "running") {
			continue
		}
		fault := cause
		if errors.Is(cause, errExecutionRestart) {
			fault = promptFault{Type: "aborted", Message: "Tool execution interrupted: " + span.Name}
		} else if span.Name == questionToolName && errors.Is(cause, context.Canceled) {
			fault = promptFault{Type: "aborted", Message: "Tool execution interrupted"}
		} else if errors.Is(cause, context.Canceled) {
			fault = shellToolFault("Command interrupted by the user before it started.")
			if span.State.Metadata != nil && (*span.State.Metadata)["shellID"] != nil {
				fault = shellToolFault("Command interrupted by the user.")
			}
		}
		if err := step.failTool(ctx, span, fault); err != nil {
			return err
		}
	}
	return nil
}

func (tools *promptTools) authorizePromptTool(ctx context.Context, sessionID string, input permissionInput) error {
	decision, err := tools.permissions.authorize(ctx, sessionID, input)
	if err != nil || decision.Effect == permissionAllow {
		return err
	}
	message := decision.Message
	if message == "" {
		message = "Permission denied: " + input.Action
	}
	return promptFault{Type: "permission.rejected", Message: message}
}
