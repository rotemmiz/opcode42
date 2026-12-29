package serverv2

import (
	"errors"
	"net/http"

	"github.com/rotemmiz/opcode42/internal/id"

	"github.com/rotemmiz/opcode42/internal/session"
)

func (writer sessionWriter) update(w http.ResponseWriter, r *http.Request) {
	var patch session.V2Patch
	id, ok := sessionPathID(w, r)
	if !ok || !decodeMutation(w, r, "update", &patch) {
		return
	}
	err := writer.applyMutation(func() ([]session.V2MutationEvent, error) {
		return writer.sessions.UpdateV2(r.Context(), id, patch)
	})
	writeMutationResult(w, r, id, err)
}

func (writer sessionWriter) selectAgent(w http.ResponseWriter, r *http.Request) {
	var payload struct{ Agent string }
	id, ok := sessionPathID(w, r)
	if !ok || !decodeMutation(w, r, "selectAgent", &payload) {
		return
	}
	err := writer.applyMutation(func() ([]session.V2MutationEvent, error) {
		return writer.sessions.SelectV2Agent(r.Context(), id, payload.Agent)
	})
	writeMutationResult(w, r, id, err)
}

func (writer sessionWriter) selectModel(w http.ResponseWriter, r *http.Request) {
	var payload struct{ Model writeModel }
	id, ok := sessionPathID(w, r)
	if !ok || !decodeMutation(w, r, "selectModel", &payload) {
		return
	}
	err := writer.applyMutation(func() ([]session.V2MutationEvent, error) {
		return writer.sessions.SelectV2Model(r.Context(), id, payload.Model)
	})
	writeMutationResult(w, r, id, err)
}

func (writer sessionWriter) view(w http.ResponseWriter, r *http.Request) {
	var payload struct{ Idle float64 }
	id, ok := sessionPathID(w, r)
	if !ok || !decodeMutation(w, r, "viewSession", &payload) {
		return
	}
	err := writer.applyMutation(func() ([]session.V2MutationEvent, error) {
		return writer.sessions.ViewV2(r.Context(), id, payload.Idle)
	})
	writeMutationResult(w, r, id, err)
}

func decodeMutation(w http.ResponseWriter, r *http.Request, schema string, into any) bool {
	if !acceptJSON(w, r) {
		return false
	}
	value, ok := readV2Payload(w, r, schema)
	if !ok {
		return false
	}
	if invalid := decodeSessionWritePayload(value, into); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return false
	}
	return true
}

func (writer sessionWriter) remove(w http.ResponseWriter, r *http.Request) {
	id, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	var removed []string
	err := writer.applyMutation(func() ([]session.V2MutationEvent, error) {
		events, err := writer.sessions.RemoveV2(r.Context(), id)
		if writer.removeTerminals != nil {
			for _, event := range events {
				if event.Type == "session.deleted" {
					removed = append(removed, event.Data.SessionID)
				}
			}
		}
		return events, err
	})
	if err == nil && len(removed) > 0 {
		writer.removeTerminals(removed)
	}
	writeMutationResult(w, r, id, err)
}

func (writer sessionWriter) applyMutation(mutate func() ([]session.V2MutationEvent, error)) error {
	defer writer.lockMutations()()
	events, err := mutate()
	if err != nil {
		return err
	}
	writer.publishMutations(events)
	return nil
}

func (writer sessionWriter) publishMutations(events []session.V2MutationEvent) {
	for _, event := range events {
		if writer.revokeBrowser != nil && (event.Type == "session.deleted" || event.Type == "session.moved") {
			writer.revokeBrowser(event.Data.SessionID)
		}
		if event.Type == "session.deleted" && writer.removeRuns != nil {
			writer.removeRuns(event.Data.SessionID)
		}
		if event.ID == "" {
			event.ID = id.Ascending(id.Event)
		}
		directory := event.Directory
		if event.Type == "session.deleted" {
			directory = ""
		}
		writer.events.publishSessionID(event.ID, event.Type, event.Sequence, event.Version, directory, event.Data, event.Data.SessionID, event.Created)
		if event.Type == "session.deleted" && writer.removeDecisions != nil {
			writer.removeDecisions(event.Data.SessionID, event.Directory)
		}
	}
}

func writeMutationResult(w http.ResponseWriter, r *http.Request, id string, err error) {
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeSessionNotFound(w, id)
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
