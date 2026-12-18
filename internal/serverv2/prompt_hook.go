package serverv2

import (
	"context"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/session"
)

type promptHookEvent struct {
	SessionID string         `json:"sessionID"`
	MessageID string         `json:"messageID"`
	Prompt    map[string]any `json:"prompt"`
	Metadata  any            `json:"metadata,omitempty"`
	Delivery  string         `json:"delivery"`
}

func (inbox promptInbox) applyPromptHook(ctx context.Context, directory string, item *session.InboxItem, payload map[string]any) (
	map[string]any, bool, error,
) {
	hooks, err := inbox.plugins.sessionHooks(ctx, directory)
	if err != nil || !hooks.has(pluginbridge.V2PromptHook) {
		return payload, false, err
	}
	result, err := invokePromptHook(ctx, hooks, item, payload)
	return result, true, err
}

func invokePromptHook(ctx context.Context, hooks sessionHooks, item *session.InboxItem, payload map[string]any) (map[string]any, error) {
	event := promptHookEvent{SessionID: item.SessionID, MessageID: item.ID, Delivery: item.Delivery,
		Prompt: make(map[string]any, 4), Metadata: payload["metadata"]}
	fields := []string{"text", "files", "agents", "skills"}
	for _, field := range fields {
		if value, ok := payload[field]; ok {
			event.Prompt[field] = value
		}
	}
	event, err := triggerSessionHook(ctx, hooks, pluginbridge.V2PromptHook, event)
	if err != nil {
		return nil, err
	}

	updated := map[string]any{"delivery": event.Delivery}
	for _, field := range fields {
		if value, ok := event.Prompt[field]; ok {
			updated[field] = value
		}
	}
	if event.Metadata != nil {
		updated["metadata"] = event.Metadata
	}
	value, err := decodeSessionWriteValue(sessionWriteSchema("prompt"), updated, "")
	if err != nil {
		return nil, err
	}
	result := value.(map[string]any)
	item.Delivery = event.Delivery
	delete(result, "delivery")
	return result, nil
}
