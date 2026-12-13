package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/rotemmiz/opcode42/internal/session"
)

func (inbox promptInbox) admitSynthetic(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "synthetic")
	if !ok {
		return
	}
	item, resume := prepareInboxInput(sessionID, "synthetic", value)
	payload, err := json.Marshal(value)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	item.Payload = payload
	// An accepted synthetic input can be committed even if the caller disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	receipt, err := inbox.persistSynthetic(ctx, item, resume)
	if errors.Is(err, session.ErrInboxIDConflict) {
		writeInboxConflict(w, item.ID, "Synthetic input ID conflicts with an existing durable record: "+item.ID)
		return
	}
	if err != nil {
		writeInboxError(w, r, sessionID, item.ID, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[session.InboxItem]{receipt})
}

func (inbox promptInbox) persistSynthetic(ctx context.Context, item session.InboxItem, resume bool) (session.InboxItem, error) {
	defer inbox.writer.lockMutations()()
	row, err := inbox.writer.sessions.GetV2(ctx, item.SessionID)
	if err != nil {
		return session.InboxItem{}, err
	}
	return inbox.persistSyntheticLocked(ctx, row, item, resume)
}

func (inbox promptInbox) persistSyntheticLocked(ctx context.Context, row session.ReadRow, item session.InboxItem, resume bool) (session.InboxItem, error) {
	item.Time.Created = time.Now().UnixMilli()
	receipt, err := inbox.enqueue(ctx, inbox.sessionDirectory(row), item)
	if err == nil && resume {
		inbox.resumeSynthetic(row)
	}
	return receipt, err
}

func (inbox promptInbox) sessionDirectory(row session.ReadRow) string {
	if row.Directory != "" {
		return row.Directory
	}
	return inbox.writer.cwd
}

func (inbox promptInbox) resumeSynthetic(row session.ReadRow) {
	stagedRevert := row.Native != nil && len(row.Native.Revert) != 0
	if !stagedRevert && inbox.wake != nil {
		inbox.wake(row.ID)
	}
}
