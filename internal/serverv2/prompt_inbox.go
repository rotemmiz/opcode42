package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
)

const (
	inboxSteer = "steer"
	inboxQueue = "queue"
)

type promptInbox struct {
	writer    sessionWriter
	wake      func(string)
	wakeSkill func(string)
	plugins   *pluginRoutes
}

type inboxEventData struct {
	SessionID string        `json:"sessionID"`
	InboxID   string        `json:"inboxID"`
	Delivery  string        `json:"delivery,omitempty"`
	Item      *inboxPayload `json:"item,omitempty"`
}

type inboxPayload struct {
	Type     string          `json:"type"`
	Payload  json.RawMessage `json:"payload"`
	Delivery string          `json:"delivery"`
}

type dataResponse[T any] struct {
	Data T `json:"data"`
}

func (inbox promptInbox) admit(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "prompt")
	if !ok {
		return
	}
	row, directory, ok := inbox.location(w, r, sessionID)
	if !ok {
		return
	}
	item, resume := prepareInboxInput(sessionID, "user", value)
	if inbox.replay(w, r, item, resume) {
		return
	}
	value, hooked, err := inbox.applyPromptHook(r.Context(), directory, &item, value)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if invalid := inbox.preparePayload(r.Context(), directory, value); invalid != nil {
		if !inbox.replay(w, r, item, resume) {
			writeJSON(w, invalid.status, invalid)
		}
		return
	}
	payload, err := json.Marshal(value)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	item.Payload = payload
	item.Time.Created = time.Now().UnixMilli()
	receipt, err := inbox.persistAdmission(r.Context(), directory, item, row, hooked)
	if err != nil {
		writeInboxError(w, r, sessionID, item.ID, err)
		return
	}
	if resume && inbox.wake != nil {
		inbox.wake(sessionID)
	}
	writeJSON(w, http.StatusOK, dataResponse[session.InboxItem]{receipt})
}

func prepareInboxInput(sessionID, kind string, payload map[string]any) (session.InboxItem, bool) {
	messageID, _ := payload["id"].(string)
	if messageID == "" {
		messageID = id.Ascending(id.Message)
	}
	delivery, _ := payload["delivery"].(string)
	if delivery == "" {
		delivery = inboxSteer
	}
	resume, supplied := payload["resume"].(bool)
	delete(payload, "id")
	delete(payload, "delivery")
	delete(payload, "resume")
	return session.InboxItem{ID: messageID, SessionID: sessionID, Type: kind, Delivery: delivery}, !supplied || resume
}

func (inbox promptInbox) location(w http.ResponseWriter, r *http.Request, sessionID string) (session.ReadRow, string, bool) {
	row, err := inbox.writer.sessions.GetV2(r.Context(), sessionID)
	if err != nil {
		writeInboxError(w, r, sessionID, "", err)
		return session.ReadRow{}, "", false
	}
	directory := row.Directory
	if directory == "" {
		directory = inbox.writer.cwd
	}
	if info, err := os.Stat(directory); errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		writeJSON(w, http.StatusNotFound, locationNotFound{
			Tag: "LocationNotFoundError", Location: map[string]string{"directory": row.Directory},
			Message: "Location not found: " + row.Directory,
		})
		return session.ReadRow{}, "", false
	} else if err != nil {
		writeUnexpected(w, r, err)
		return session.ReadRow{}, "", false
	}
	holdLocation(r.Context(), directory)
	return row, directory, true
}

func (inbox promptInbox) replay(w http.ResponseWriter, r *http.Request, item session.InboxItem, resume bool) bool {
	receipt, _, found, err := inbox.writer.sessions.FindInboxReceiptV2(r.Context(), item)
	if err != nil {
		writeInboxError(w, r, item.SessionID, item.ID, err)
		return true
	}
	if !found {
		return false
	}
	if resume && inbox.wake != nil {
		inbox.wake(item.SessionID)
	}
	writeJSON(w, http.StatusOK, dataResponse[session.InboxItem]{receipt})
	return true
}

func (inbox promptInbox) persistAdmission(ctx context.Context, directory string, item session.InboxItem, initial session.ReadRow, hooked bool) (session.InboxItem, error) {
	defer inbox.writer.lockMutations()()
	if hooked {
		// Hooks run outside the mutation lock so a callback may update its
		// session. Do not admit into a moved or replaced session afterward.
		row, err := inbox.writer.sessions.GetV2(ctx, item.SessionID)
		if err != nil {
			return session.InboxItem{}, err
		}
		if row.Slug != initial.Slug || row.Directory != initial.Directory || row.Time.Created != initial.Time.Created {
			return session.InboxItem{}, session.ErrNotFound
		}
	}
	return inbox.enqueue(ctx, directory, item)
}

// enqueue publishes the admission under the session mutation lock.
func (inbox promptInbox) enqueue(ctx context.Context, directory string, item session.InboxItem) (session.InboxItem, error) {
	receipt, changed, seq, err := inbox.writer.sessions.EnqueueV2(inbox.writer.mediaContext(ctx, directory), item)
	if err == nil && changed {
		inbox.publishAdmission(directory, receipt, seq)
	}
	return receipt, err
}

func (inbox promptInbox) publishAdmission(directory string, item session.InboxItem, seq int64) {
	data := inboxEventData{SessionID: item.SessionID, InboxID: item.ID,
		Item: &inboxPayload{Type: item.Type, Payload: item.Payload, Delivery: item.Delivery}}
	inbox.writer.events.publishSession("session.inbox.enqueued", seq, 1, directory, data, item.SessionID, item.Time.Created)
}

func (inbox promptInbox) list(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	items, err := inbox.writer.sessions.ListInboxMediaV2(r.Context(), sessionID, inbox.writer.mediaRefs(r, sessionID))
	if err != nil {
		writeInboxError(w, r, sessionID, "", err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[[]session.InboxItem]{items})
}

func (inbox promptInbox) changeDelivery(w http.ResponseWriter, r *http.Request) {
	sessionID, itemID, ok := inboxPath(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "delivery")
	if !ok {
		return
	}
	delivery := value["delivery"].(string)
	changed, err := inbox.change(r.Context(), sessionID, itemID, delivery)
	if errors.Is(err, session.ErrInboxNotFound) {
		writeInboxConflict(w, itemID, "Pending input cannot change to "+delivery+": "+itemID)
		return
	}
	if err != nil {
		writeInboxError(w, r, sessionID, itemID, err)
		return
	}
	if changed && delivery == inboxSteer && inbox.wake != nil {
		inbox.wake(sessionID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (inbox promptInbox) cancel(w http.ResponseWriter, r *http.Request) {
	sessionID, itemID, ok := inboxPath(w, r)
	if !ok {
		return
	}
	if _, err := inbox.change(r.Context(), sessionID, itemID, ""); err != nil {
		writeInboxError(w, r, sessionID, itemID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (inbox promptInbox) change(ctx context.Context, sessionID, itemID, delivery string) (bool, error) {
	defer inbox.writer.lockMutations()()
	var err error
	data := inboxEventData{SessionID: sessionID, InboxID: itemID, Delivery: delivery}
	kind := "session.inbox.delivery.changed"
	var changed bool
	var seq int64
	if delivery == "" {
		kind = "session.inbox.cancelled"
		changed, seq, err = inbox.writer.sessions.CancelInboxV2(ctx, sessionID, itemID)
	} else {
		changed, seq, err = inbox.writer.sessions.SetInboxDeliveryV2(ctx, sessionID, itemID, delivery)
	}
	if err == nil && changed {
		inbox.writer.events.publishSession(kind, seq, 1, "", data, sessionID, time.Now().UnixMilli())
	}
	return changed, err
}

func readV2Payload(w http.ResponseWriter, r *http.Request, schema string) (map[string]any, bool) {
	value, err := readSessionWritePayload(r, schema)
	if err == nil {
		return value, true
	}
	var invalid *invalidRequestError
	if errors.As(err, &invalid) {
		writeJSON(w, http.StatusBadRequest, invalid)
	} else {
		writeUnexpected(w, r, err)
	}
	return nil, false
}

func inboxPath(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return "", "", false
	}
	itemID, err := url.PathUnescape(chi.URLParam(r, "inboxID"))
	if err != nil || !utf8.ValidString(itemID) {
		notFound(w, r)
		return "", "", false
	}
	if !strings.HasPrefix(itemID, "msg_") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "inboxID", `Expected a string starting with "msg_"`))
		return "", "", false
	}
	return sessionID, itemID, true
}

func writeInboxError(w http.ResponseWriter, r *http.Request, sessionID, itemID string, err error) {
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeSessionNotFound(w, sessionID)
	case errors.Is(err, session.ErrInboxIDConflict):
		writeInboxConflict(w, itemID, "Prompt message ID conflicts with an existing durable record: "+itemID)
	default:
		writeUnexpected(w, r, err)
	}
}

func writeInboxConflict(w http.ResponseWriter, itemID, message string) {
	writeJSON(w, http.StatusConflict, struct {
		apiError
		Resource string `json:"resource"`
	}{apiError{Tag: "ConflictError", Message: message}, itemID})
}
