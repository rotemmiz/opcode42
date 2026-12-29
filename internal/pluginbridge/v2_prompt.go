package pluginbridge

import (
	"context"
	"encoding/json"
)

// V2PromptHook names the request-scoped prompt admission callback.
const V2PromptHook = "session.hook.prompt"

// CallPromptHook follows the admission's lifetime and cancels the Effect if the request ends.
func (plugin *V2Plugin) CallPromptHook(ctx context.Context, event json.RawMessage) (json.RawMessage, error) {
	return plugin.peer.call(ctx, V2PromptHook, event)
}
