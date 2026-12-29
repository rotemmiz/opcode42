package tui

import (
	"encoding/json"
	"slices"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeToolEvent struct {
	SessionID string               `json:"sessionID"`
	MessageID string               `json:"assistantMessageID"`
	ID        string               `json:"id"`
	Name      string               `json:"name"`
	Input     json.RawMessage      `json:"input"`
	Text      string               `json:"text"`
	Metadata  json.RawMessage      `json:"metadata"`
	Content   []json.RawMessage    `json:"content"`
	Error     *openv2.MessageError `json:"error"`
}

func (s store) reduceNativeTool(session string, event openv2.Event) store {
	var data nativeToolEvent
	if json.Unmarshal(event.Data, &data) != nil || data.SessionID != session || data.MessageID == "" || data.ID == "" {
		return s
	}
	parts := s.parts[data.MessageID]
	var previous Part
	for _, part := range parts {
		if part.Type == "tool" && part.CallID == data.ID {
			previous = part
			break
		}
	}
	stage, _ := parseToolState(previous.State)
	if nativeToolFinished(stage) {
		return s
	}
	if previous.ID == "" {
		if event.Type != "session.tool.input.started" || data.Name == "" {
			return s
		}
		// Tool frames identify the call, while the final transcript supplies
		// its content ordinal. Keep the live part distinct until reconciliation.
		previous = Part{ID: nativeContentID(data.MessageID, len(parts)) + ":tool:" + data.ID,
			MessageID: data.MessageID, SessionID: session, Type: "tool", Tool: data.Name, CallID: data.ID,
			Time: PartTime{Start: int64(event.Created)}}
		stage.Status = "streaming"
	}
	switch event.Type {
	case "session.tool.input.started":
		if stage.Status != "streaming" {
			return s
		}
	case "session.tool.input.ended":
		if stage.Status == "streaming" && json.Valid([]byte(data.Text)) {
			stage.Input = json.RawMessage(data.Text)
		}
	case "session.tool.called":
		stage.Status, stage.Input = "running", data.Input
	case "session.tool.progress":
		stage.Status = "running"
		stage = nativeToolProgress(stage, data.Metadata)
	case "session.tool.success", "session.tool.failed":
		stage.Status, stage.Output = "completed", nativeToolText(data.Content)
		if data.Error != nil {
			stage.Status, stage.Error = "error", data.Error.Message
		}
		if len(data.Metadata) > 0 {
			stage.Metadata = data.Metadata
		}
		previous.Time.End = int64(event.Created)
	default:
		return s
	}
	previous.State, _ = json.Marshal(stage)
	s.parts[data.MessageID] = upsertByID(parts, previous, func(part Part) string { return part.ID })
	s.version++
	return s
}

func nativeToolProgress(stage toolState, metadata json.RawMessage) toolState {
	var progress struct {
		Output *string `json:"output"`
		Title  string  `json:"title"`
	}
	if json.Unmarshal(metadata, &progress) == nil {
		stage.Metadata = metadata
		if progress.Output != nil {
			stage.Output = *progress.Output
		}
		if progress.Title != "" {
			stage.Title = progress.Title
		}
	}
	return stage
}

func nativeToolFinished(state toolState) bool {
	return state.Status == "completed" || state.Status == "error"
}

func (s store) mergeNativeTool(incoming Part) (store, Part) {
	parts := s.parts[incoming.MessageID]
	for _, previous := range parts {
		if previous.Type != "tool" || previous.CallID != incoming.CallID {
			continue
		}
		oldStage, _ := parseToolState(previous.State)
		newStage, _ := parseToolState(incoming.State)
		if !nativeToolFinished(newStage) && (nativeToolFinished(oldStage) || oldStage.Output != "") {
			previous.ID = incoming.ID
			incoming = previous
		}
		break
	}
	s.parts[incoming.MessageID] = slices.DeleteFunc(parts, func(previous Part) bool {
		return previous.Type == "tool" && previous.CallID == incoming.CallID && previous.ID != incoming.ID
	})
	return s, incoming
}
