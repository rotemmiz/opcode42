package tui

import (
	"encoding/json"
	"strings"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

// reduceNativeTranscript folds native assistant lifecycle frames into the same
// renderer state as durable V2 history. The connection owner supplies the
// active session and delivers each event once in socket order.
func (s store) reduceNativeTranscript(session string, event openv2.Event) store {
	if strings.HasPrefix(event.Type, "session.tool.") {
		return s.reduceNativeTool(session, event)
	}
	switch event.Type {
	case "session.step.started", "session.text.started", "session.text.delta", "session.text.ended",
		"session.reasoning.started", "session.reasoning.delta", "session.reasoning.ended":
	default:
		return s
	}
	var data struct {
		SessionID string        `json:"sessionID"`
		MessageID string        `json:"assistantMessageID"`
		Ordinal   *int          `json:"ordinal"`
		Started   float64       `json:"started"`
		Agent     string        `json:"agent"`
		Model     *openv2.Model `json:"model"`
		Text      *string       `json:"text"`
		Delta     *string       `json:"delta"`
	}
	if json.Unmarshal(event.Data, &data) != nil || data.SessionID != session || data.MessageID == "" {
		return s
	}
	existing := s.messages[session]
	if event.Type == "session.step.started" {
		for _, message := range existing {
			if message.ID == data.MessageID {
				return s
			}
		}
		created := data.Started
		if created == 0 {
			created = event.Created
		}
		message := Message{ID: data.MessageID, SessionID: session, Role: "assistant", Agent: data.Agent, Created: created}
		if data.Model != nil {
			message.ProviderID, message.ModelID, message.Variant = data.Model.ProviderID, data.Model.ID, data.Model.Variant
		}
		s.messages[session] = mergeMessages(existing, message)
		s.version++
		return s
	}
	if data.Ordinal == nil || *data.Ordinal < 0 {
		return s
	}
	kind := "text"
	if strings.HasPrefix(event.Type, "session.reasoning.") {
		kind = "reasoning"
	}
	id := nativeContentID(data.MessageID, *data.Ordinal)
	part := Part{
		ID: id, MessageID: data.MessageID, SessionID: session, Type: kind,
		Time: PartTime{Start: int64(event.Created)},
	}
	parts := s.parts[data.MessageID]
	for _, previous := range parts {
		if previous.ID == id {
			part = previous
			break
		}
	}
	if part.Time.Done() {
		return s
	}
	switch {
	case strings.HasSuffix(event.Type, ".ended"):
		if data.Text == nil {
			return s
		}
		part.Text = *data.Text
		part.Time.End = int64(event.Created)
	case strings.HasSuffix(event.Type, ".delta"):
		if data.Delta == nil {
			return s
		}
		part.Text += *data.Delta
	}
	s.parts[data.MessageID] = upsertByID(parts, part, func(row Part) string { return row.ID })
	s.version++
	return s
}

// ingestNativePage reconciles durable history without replacing a longer live
// part when an unfinished assistant step advances during the HTTP read.
func (s store) ingestNativePage(session string, items []wireWithParts) store {
	for i := range items {
		item := &items[i]
		for j := range item.Parts {
			incoming := item.Parts[j]
			if incoming.Type == "tool" && incoming.CallID != "" {
				s, item.Parts[j] = s.mergeNativeTool(incoming)
				continue
			}
			if item.Info.Role == "shell" && !incoming.Time.Done() {
				for _, previous := range s.parts[item.Info.ID] {
					if previous.ID == incoming.ID && previous.Time.Done() {
						item.Parts[j] = previous
						break
					}
				}
				continue
			}
			if incoming.Time.Done() || (incoming.Type != "text" && incoming.Type != "reasoning") {
				continue
			}
			for _, previous := range s.parts[item.Info.ID] {
				if previous.ID == incoming.ID && strings.HasPrefix(previous.Text, incoming.Text) {
					item.Parts[j] = previous
					break
				}
			}
		}
	}
	return s.ingestHistory(session, items)
}
