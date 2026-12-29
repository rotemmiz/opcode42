package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

// Effect plugins receive daemon-wide session lifecycle events from the public feed.
func (feed *eventFeed) subscribePlugin(types []string) (pluginbridge.V2PluginEvents, error) {
	filter := make(eventFilter, len(types))
	for _, kind := range types {
		switch kind {
		case "session.moved", "session.deleted":
			filter[kind] = struct{}{}
		default:
			return pluginbridge.V2PluginEvents{}, fmt.Errorf("unsupported plugin event %q", kind)
		}
	}
	if len(filter) == 0 {
		return pluginbridge.V2PluginEvents{}, errors.New("plugin session event types are required")
	}
	sub := feed.subscribe(filter)
	return pluginbridge.V2PluginEvents{
		Close:      func() { feed.unsubscribe(sub) },
		Done:       sub.done,
		Overflowed: func() bool { return sub.overflow },
		Next: func(ctx context.Context) (json.RawMessage, error) {
			select {
			case <-sub.done:
				return nil, nil
			default:
			}
			select {
			case <-sub.done:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			case frame := <-sub.frames:
				feed.consume(sub, frame)
				return json.RawMessage(bytes.TrimSpace(bytes.TrimPrefix(frame, []byte("data: ")))), nil
			}
		},
	}, nil
}
