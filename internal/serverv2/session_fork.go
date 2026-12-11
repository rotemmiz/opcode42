package serverv2

import (
	"errors"
	"net/http"

	"github.com/rotemmiz/opcode42/internal/session"
)

func (writer sessionWriter) fork(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	var payload struct {
		Before *string `json:"before"`
	}
	if !ok || !decodeMutation(w, r, "fork", &payload) {
		return
	}

	defer writer.lockMutations()()
	fork, err := writer.sessions.ForkV2(r.Context(), sessionID, payload.Before)
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeSessionNotFound(w, sessionID)
	case errors.Is(err, session.ErrV2ForkBoundaryNotFound):
		writeMessageNotFound(w, sessionID, *payload.Before)
	case errors.Is(err, session.ErrV2ForkEmpty):
		writeJSON(w, http.StatusBadRequest, invalidRequestError{
			apiError: apiError{Tag: "InvalidRequestError", Message: "Cannot fork empty session: " + sessionID},
			Kind:     "empty_session",
		})
	case err != nil:
		writeUnexpected(w, r, err)
	default:
		writer.publishMutations([]session.V2MutationEvent{fork.Event})
		promptInbox{writer: writer}.publishAdmission(fork.Session.Directory, fork.Notice, fork.NoticeSequence)
		writeSession(w, fork.Session)
	}
}
