package serverv2

import (
	"errors"
	"net/http"

	"github.com/rotemmiz/opcode42/internal/session"
)

func (writer sessionWriter) update(w http.ResponseWriter, r *http.Request) {
	id, ok := sessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, err := readSessionWritePayload(r, "update")
	if err != nil {
		var invalid *invalidRequestError
		if errors.As(err, &invalid) {
			writeJSON(w, http.StatusBadRequest, invalid)
		} else {
			writeUnexpected(w, r, err)
		}
		return
	}
	var patch session.V2Patch
	if invalid := decodeSessionWritePayload(value, &patch); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	err = writer.applyMutation(func() ([]session.V2MutationEvent, error) {
		return writer.sessions.UpdateV2(r.Context(), id, patch)
	})
	writeMutationResult(w, r, id, err)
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
	for _, event := range events {
		if event.Type == "session.deleted" && writer.removeRuns != nil {
			writer.removeRuns(event.Data.SessionID)
		}
		writer.events.publishSession(event.Type, event.Sequence, event.Version, "", event.Data, event.Data.SessionID, event.Created)
		if event.Type == "session.deleted" && writer.removeDecisions != nil {
			writer.removeDecisions(event.Data.SessionID, event.Directory)
		}
	}
	return nil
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
