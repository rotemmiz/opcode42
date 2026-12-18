package serverv2

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

type sessionHooks []*pluginbridge.V2Plugin

func (routes *pluginRoutes) sessionHooks(ctx context.Context, directory string) (sessionHooks, error) {
	return routes.load(ctx, directory)
}

func (hooks sessionHooks) has(method string) bool {
	return slices.ContainsFunc(hooks, func(plugin *pluginbridge.V2Plugin) bool {
		_, ok := plugin.Methods()[method]
		return ok
	})
}

func triggerSessionHook[T any](ctx context.Context, hooks sessionHooks, method string, event T) (T, error) {
	data, err := json.Marshal(event)
	if err != nil {
		return event, err
	}
	wire := json.RawMessage(data)
	for _, plugin := range hooks {
		if _, ok := plugin.Methods()[method]; !ok {
			continue
		}
		if method == pluginbridge.V2PromptHook {
			wire, err = plugin.CallPromptHook(ctx, wire)
		} else {
			wire, err = plugin.Call(ctx, method, wire)
		}
		if err != nil {
			return event, fmt.Errorf("%s: %w", method, err)
		}
	}
	var result T
	err = json.Unmarshal(wire, &result)
	return result, err
}
