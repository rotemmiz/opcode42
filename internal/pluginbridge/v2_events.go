package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
)

// Leave room in the peer's callback pool for unsubscribes and other services.
const maxV2PluginEventStreams = 4

// V2PluginEvents is one bounded subscription in a plugin's location.
type V2PluginEvents struct {
	Next       func(context.Context) (json.RawMessage, error)
	Close      func()
	Done       <-chan struct{}
	Overflowed func() bool // Only read after Done closes.
}

type v2PluginEventStream struct {
	V2PluginEvents
	reading bool
}

type v2PluginEventStreams struct {
	mu      sync.Mutex
	serial  uint64
	streams map[uint64]*v2PluginEventStream
}

func (events *v2PluginEventStreams) open(ctx context.Context, subscribe func() (V2PluginEvents, error), retire func()) (uint64, error) {
	events.mu.Lock()
	defer events.mu.Unlock()
	if len(events.streams) == maxV2PluginEventStreams {
		return 0, errors.New("too many plugin event subscriptions")
	}
	subscription, err := subscribe()
	if err != nil {
		return 0, err
	}
	if events.streams == nil {
		events.streams = make(map[uint64]*v2PluginEventStream)
	}
	events.serial++
	id := events.serial
	events.streams[id] = &v2PluginEventStream{V2PluginEvents: subscription}
	go func() {
		select {
		case <-subscription.Done:
			if subscription.Overflowed() {
				retire()
			}
		case <-ctx.Done():
		}
		events.close(id)
	}()
	return id, nil
}

func (events *v2PluginEventStreams) next(ctx context.Context, id uint64) (json.RawMessage, error) {
	events.mu.Lock()
	stream := events.streams[id]
	if stream == nil {
		events.mu.Unlock()
		return nil, nil
	}
	if stream.reading {
		events.mu.Unlock()
		return nil, errors.New("plugin event subscription already has a reader")
	}
	stream.reading = true
	events.mu.Unlock()
	defer func() {
		events.mu.Lock()
		stream.reading = false
		events.mu.Unlock()
	}()
	return stream.Next(ctx)
}

func (events *v2PluginEventStreams) close(id uint64) {
	events.mu.Lock()
	stream := events.streams[id]
	delete(events.streams, id)
	events.mu.Unlock()
	if stream != nil {
		stream.Close()
	}
}
