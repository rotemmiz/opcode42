package serverv2

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rotemmiz/opcode42/internal/id"
)

const (
	eventBufferSize  = 4096
	eventBufferBytes = 32 << 20
	eventHeartbeat   = 15 * time.Second
	eventWriteLimit  = 5 * time.Second
)

type wireEvent struct {
	ID       string           `json:"id"`
	Created  int64            `json:"created,omitempty"`
	Type     string           `json:"type"`
	Metadata map[string]any   `json:"metadata,omitempty"`
	Location *sessionLocation `json:"location,omitempty"`
	Data     any              `json:"data"`
	Durable  *eventSequence   `json:"durable,omitempty"`
}

type eventSequence struct {
	AggregateID string `json:"aggregateID"`
	Seq         int64  `json:"seq"`
	Version     int    `json:"version"`
}

type eventSubscriber struct {
	filter eventFilter
	frames chan []byte
	done   chan struct{}
	queued int
}

type eventFeed struct {
	mu          sync.Mutex
	subscribers map[*eventSubscriber]struct{}
	stopping    <-chan struct{}
}

func newEventFeed(stopping <-chan struct{}) *eventFeed {
	return &eventFeed{stopping: stopping, subscribers: make(map[*eventSubscriber]struct{})}
}

func (feed *eventFeed) subscribe(filter eventFilter) *eventSubscriber {
	sub := &eventSubscriber{filter: filter, frames: make(chan []byte, eventBufferSize), done: make(chan struct{})}
	feed.mu.Lock()
	feed.subscribers[sub] = struct{}{}
	feed.mu.Unlock()
	return sub
}

func (feed *eventFeed) unsubscribe(sub *eventSubscriber) {
	feed.mu.Lock()
	if _, ok := feed.subscribers[sub]; ok {
		delete(feed.subscribers, sub)
		close(sub.done)
	}
	feed.mu.Unlock()
}

func (feed *eventFeed) publishSession(kind string, seq int64, version int, directory string, data any, sessionID string, created int64) {
	feed.publishSessionID(id.Ascending(id.Event), kind, seq, version, directory, data, sessionID, created)
}

func (feed *eventFeed) publishSessionID(eventID, kind string, seq int64, version int, directory string, data any, sessionID string, created int64) {
	feed.publishDurable(wireEvent{ID: eventID, Created: created, Type: kind, Data: data},
		sessionID, seq, version, directory)
}

func (feed *eventFeed) publishDurable(event wireEvent, sessionID string, seq int64, version int, directory string) {
	if event.ID == "" {
		event.ID = id.Ascending(id.Event)
	}
	event.Durable = &eventSequence{AggregateID: sessionID, Seq: seq, Version: version}
	if directory != "" || event.Type == "session.created" {
		event.Location = &sessionLocation{Directory: directory}
	}
	feed.publish(event)
}

func (feed *eventFeed) publishVolatile(kind, directory string, data any) {
	event := wireEvent{ID: id.Ascending(id.Event), Created: time.Now().UnixMilli(), Type: kind, Data: data}
	if directory != "" {
		event.Location = &sessionLocation{Directory: directory}
	}
	feed.publish(event)
}

func (feed *eventFeed) publish(event wireEvent) {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	if len(feed.subscribers) == 0 {
		return
	}
	frame, err := eventFrame(event)
	if err != nil {
		slog.Error("encode V2 event", "type", event.Type, "error", err)
		return
	}
	for sub := range feed.subscribers {
		if len(sub.filter) != 0 {
			if _, includes := sub.filter[event.Type]; !includes {
				continue
			}
		}
		if sub.queued+len(frame) <= eventBufferBytes {
			select {
			case sub.frames <- frame:
				sub.queued += len(frame)
				continue
			default:
			}
		}
		// An overflowing subscription reconnects and reads current state.
		delete(feed.subscribers, sub)
		close(sub.done)
	}
}

func (feed *eventFeed) serve(w http.ResponseWriter, r *http.Request) {
	filter, invalid := eventFilters(r)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}

	headers := w.Header()
	headers.Set("Content-Type", "text/event-stream")
	headers.Set("Cache-Control", "no-cache, no-transform")
	headers.Set("X-Accel-Buffering", "no")
	headers.Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Register before sending the greeting so later writes cannot be missed.
	sub := feed.subscribe(filter)
	defer feed.unsubscribe(sub)
	greeting, err := eventFrame(wireEvent{
		ID: id.Ascending(id.Event), Type: "server.connected",
		Data: struct {
			Stream string `json:"stream"`
		}{Stream: uuid.NewString()},
	})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	controller := http.NewResponseController(w)
	const heartbeat = ": heartbeat\n\n"
	greeting = append(greeting, heartbeat...)
	if err := flushEvent(w, controller, greeting); err != nil {
		return
	}

	ticker := time.NewTicker(eventHeartbeat)
	defer ticker.Stop()
	for {
		// Prefer a closed subscription over sending more of its buffered frames.
		select {
		case <-sub.done:
			return
		default:
		}
		var frame []byte
		select {
		case <-feed.stopping:
			return
		case <-r.Context().Done():
			return
		case <-sub.done:
			return
		case frame = <-sub.frames:
			feed.mu.Lock()
			sub.queued -= len(frame)
			feed.mu.Unlock()
		case <-ticker.C:
			frame = []byte(heartbeat)
		}
		if err := flushEvent(w, controller, frame); err != nil {
			return
		}
	}
}

func eventFrame(event wireEvent) ([]byte, error) {
	body, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 0, len("data: ")+len(body)+2)
	frame = append(frame, "data: "...)
	frame = append(frame, body...)
	return append(frame, '\n', '\n'), nil
}

func flushEvent(w http.ResponseWriter, controller *http.ResponseController, frame []byte) error {
	// Bound a blocked socket write so an overflowing or closing stream can exit.
	_ = controller.SetWriteDeadline(time.Now().Add(eventWriteLimit))
	if _, err := w.Write(frame); err != nil {
		return err
	}
	if err := controller.Flush(); err != nil {
		return err
	}
	_ = controller.SetWriteDeadline(time.Time{})
	return nil
}
