package tui

import (
	"encoding/json"
	"time"

	tea "charm.land/bubbletea/v2"

	opcode42client "github.com/rotemmiz/opcode42/sdk/go"
)

// sseFlushMS is the SSE client batch window (plan 08 / opencode sdk.tsx /
// Android SseManager FLUSH_FRAME_MS). Events that arrive within this window
// are applied in one Update + one rerenderFull — without it, listenCmd was
// 1:1 and a burst of message.part.delta paid a full body rebuild per token
// (multi-second lag vs opencode on the same session).
const sseFlushMS = 16 * time.Millisecond

// sseBatchMsg is a coalesced flush of one or more SSE events.
type sseBatchMsg struct {
	evs []opcode42client.SSEEvent
}

// listenCmd waits for the next event, then drains for up to sseFlushMS so a
// token burst becomes one Bubble Tea message. Re-issued after each flush.
func listenCmd(s *opcode42client.EventStream) tea.Cmd {
	return func() tea.Msg {
		if s == nil {
			return sseClosedMsg{}
		}
		ev, ok := <-s.Events()
		if !ok {
			return sseClosedMsg{}
		}
		batch := []opcode42client.SSEEvent{ev}
		timer := time.NewTimer(sseFlushMS)
		defer timer.Stop()
		for {
			select {
			case ev, ok := <-s.Events():
				if !ok {
					return sseBatchMsg{evs: coalesceSSEEvents(batch)}
				}
				batch = append(batch, ev)
			case <-timer.C:
				return sseBatchMsg{evs: coalesceSSEEvents(batch)}
			}
		}
	}
}

// coalesceSSEEvents concatenates consecutive message.part.delta events that
// share (messageID, partID, field), matching opencode server-sdk.tsx
// coalesceServerEvents. Other events pass through in order.
func coalesceSSEEvents(evs []opcode42client.SSEEvent) []opcode42client.SSEEvent {
	if len(evs) <= 1 {
		return evs
	}
	out := make([]opcode42client.SSEEvent, 0, len(evs))
	for _, ev := range evs {
		if ev.Type != "message.part.delta" || len(out) == 0 {
			out = append(out, ev)
			continue
		}
		prev := &out[len(out)-1]
		if prev.Type != "message.part.delta" {
			out = append(out, ev)
			continue
		}
		var a, b partDeltaProps
		if !decode(prev.Properties, &a) || !decode(ev.Properties, &b) ||
			a.MessageID != b.MessageID || a.PartID != b.PartID || a.Field != b.Field {
			out = append(out, ev)
			continue
		}
		a.Delta += b.Delta
		// Prefer the newer event's sessionID if present.
		if b.SessionID != "" {
			a.SessionID = b.SessionID
		}
		raw, err := json.Marshal(a)
		if err != nil {
			out = append(out, ev)
			continue
		}
		prev.Properties = raw
		// Keep the later event id (newest wins) so tracing stays coherent.
		if ev.ID != "" {
			prev.ID = ev.ID
		}
	}
	return out
}

// partDeltaProps is the message.part.delta properties shape.
type partDeltaProps struct {
	SessionID string `json:"sessionID,omitempty"`
	MessageID string `json:"messageID"`
	PartID    string `json:"partID"`
	Field     string `json:"field"`
	Delta     string `json:"delta"`
}
