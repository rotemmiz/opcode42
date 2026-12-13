package serverv2

import (
	"errors"
	"net/http"

	"github.com/rotemmiz/opcode42/internal/session"
)

type sessionLogSynced struct {
	Type        string `json:"type"`
	AggregateID string `json:"aggregateID"`
	Sequence    *int64 `json:"seq,omitempty"`
}

func sessionLogHandler(store *session.Store, stopping <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := sessionPathID(w, r)
		if !ok {
			return
		}
		after, reason := queryString(r.URL.RawQuery, "after")
		if reason == "" && after != nil {
			switch cursor, valid := parseQueryInteger(*after); {
			case !valid:
				reason = "Expected an integer"
			case cursor < 0:
				reason = "Expected a value greater than or equal to 0"
			}
		}
		if reason != "" {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "after", reason))
			return
		}
		follow, reason := queryString(r.URL.RawQuery, "follow")
		if reason != "" || (follow != nil && *follow != "true" && *follow != "false") {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "follow", `Expected "true" | "false"`))
			return
		}

		sequence, err := store.V2LogWatermark(r.Context(), id)
		if errors.Is(err, session.ErrNotFound) {
			writeSessionNotFound(w, id)
			return
		}
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		// Stock local serve retains sequence counters without retaining event
		// payloads. The sync marker reflects the latest sequence at any cursor.
		frame, err := eventFrame(sessionLogSynced{Type: "log.synced", AggregateID: id, Sequence: sequence})
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if err := flushEvent(w, http.NewResponseController(w), frame); err != nil || follow == nil || *follow == "false" || r.Method == http.MethodHead {
			return
		}
		select {
		case <-r.Context().Done():
		case <-stopping:
		}
	}
}
