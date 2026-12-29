package serverv2

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
)

const formRetention = 10 * time.Minute

const (
	formGlobalSession = "global"
	formPending       = "pending"
	formAnswered      = "answered"
	formCancelled     = "cancelled"
)

type formCreatePayload struct {
	ID       *string         `json:"id,omitempty"`
	Title    string          `json:"title"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
	Fields   []formField     `json:"fields"`
}

type formInfo struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionID"`
	Title     string          `json:"title"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	Fields    []formField     `json:"fields"`
}

type formState struct {
	Status  string          `json:"status"`
	Answer  *map[string]any `json:"answer,omitempty"`
	Message *string         `json:"message,omitempty"`
}

type formDetail struct {
	formInfo
	State formState `json:"state"`
}

type formScope struct {
	sessionID string
	directory string
}

type formError struct {
	status int
	body   any
}

func (e *formError) Error() string { return http.StatusText(e.status) }

type formEntry struct {
	formDetail
	directory string
	expires   time.Time
	done      chan<- formState
}

type formLocationCache struct {
	byID    map[string]*list.Element
	entries list.List
}

// Each released form belongs to a location's process-local cache. Pending
// forms stay until settled and settled details expire after ten minutes.
type v2Forms struct {
	writer    sessionWriter
	mu        sync.Mutex
	locations map[string]*formLocationCache
	settled   list.List
}

func newV2Forms(writer sessionWriter) *v2Forms {
	return &v2Forms{writer: writer, locations: make(map[string]*formLocationCache)}
}

func (forms *v2Forms) listGlobalForms(w http.ResponseWriter, r *http.Request) {
	directory := normalizeRequestedDirectory(requestDirectory(r, forms.writer.cwd))
	if !forms.checkLocation(w, r, directory) {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Location sessionLocation `json:"location"`
		Data     []formInfo      `json:"data"`
	}{sessionLocation{Directory: directory}, forms.list(formScope{directory: directory})})
}

func (forms *v2Forms) listForms(w http.ResponseWriter, r *http.Request) {
	scope, ok := forms.sessionScope(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Data []formInfo `json:"data"`
	}{forms.list(scope)})
}

func (forms *v2Forms) list(scope formScope) []formInfo {
	forms.mu.Lock()
	defer forms.mu.Unlock()
	forms.prune(time.Now())
	pending := make([]formInfo, 0)
	if cache := forms.locations[scope.directory]; cache != nil {
		for e := cache.entries.Front(); e != nil; e = e.Next() {
			entry := e.Value.(*formEntry)
			if entry.State.Status == formPending && (scope.sessionID == "" || entry.SessionID == scope.sessionID) {
				pending = append(pending, entry.formInfo)
			}
		}
	}
	return pending
}

func (forms *v2Forms) createForm(w http.ResponseWriter, r *http.Request) {
	scope, ok := forms.sessionScope(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	payload, ok := readV2Payload(w, r, "formCreate")
	if !ok {
		return
	}
	var input formCreatePayload
	if invalid := decodeSessionWritePayload(payload, &input); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	form, err := forms.create(r.Context(), scope, input, nil)
	if err != nil {
		writeFormError(w, r, scope.sessionID, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Data formInfo `json:"data"`
	}{form})
}

func (forms *v2Forms) create(ctx context.Context, scope formScope, input formCreatePayload, done chan<- formState) (formInfo, error) {
	defer forms.writer.lockMutations()()
	if err := forms.checkOwner(ctx, scope); err != nil {
		return formInfo{}, err
	}
	forms.mu.Lock()
	defer forms.mu.Unlock()
	forms.prune(time.Now())

	var formID string
	if input.ID != nil {
		formID = *input.ID
	} else {
		formID = id.Ascending(id.Prefix("frm"))
	}
	cache := forms.locations[scope.directory]
	if cache != nil && cache.lookup(formID) != nil {
		return formInfo{}, &formError{http.StatusConflict, struct {
			apiError
			Resource string `json:"resource"`
		}{apiError{Tag: "ConflictError", Message: "Form already exists: " + formID}, formID}}
	}
	if invalid := validateFormFields(input.Fields); invalid != "" {
		return formInfo{}, &formError{http.StatusBadRequest, struct {
			apiError
			Field string `json:"field"`
		}{apiError{Tag: "InvalidRequestError", Message: invalid}, "fields"}}
	}
	if cache == nil {
		cache = &formLocationCache{byID: make(map[string]*list.Element)}
		forms.locations[scope.directory] = cache
	}
	info := formInfo{ID: formID, SessionID: scope.sessionID, Title: input.Title, Metadata: input.Metadata, Fields: input.Fields}
	entry := &formEntry{formDetail: formDetail{formInfo: info, State: formState{Status: formPending}}, directory: scope.directory, done: done}
	cache.byID[formID] = cache.entries.PushBack(entry)
	forms.writer.events.publishVolatile("form.created", scope.directory, struct {
		Form formInfo `json:"form"`
	}{info})
	return info, nil
}

// ask uses the same cache and settlement events as an HTTP-created form.
func (forms *v2Forms) ask(ctx context.Context, scope formScope, input formCreatePayload) (formState, error) {
	done := make(chan formState, 1)
	form, err := forms.create(ctx, scope, input, done)
	if err != nil {
		return formState{}, err
	}
	select {
	case state, ok := <-done:
		if !ok {
			return formState{}, locationInteractionCancelled
		}
		return state, ctx.Err()
	case <-ctx.Done():
		// A reply or location disposal can win the race to settle the form.
		_ = forms.settle(context.WithoutCancel(ctx), scope, form.ID, formState{Status: formCancelled}, done)
		return formState{}, ctx.Err()
	}
}

func (forms *v2Forms) getForm(w http.ResponseWriter, r *http.Request) {
	scope, formID, ok := forms.formPath(w, r)
	if !ok {
		return
	}
	entry, err := forms.detail(scope, formID)
	if err != nil {
		writeFormError(w, r, scope.sessionID, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Data formDetail `json:"data"`
	}{entry})
}

func (forms *v2Forms) detail(scope formScope, id string) (formDetail, error) {
	forms.mu.Lock()
	defer forms.mu.Unlock()
	forms.prune(time.Now())
	entry := forms.lookup(scope, id)
	if entry == nil {
		return formDetail{}, formNotFound(id)
	}
	return entry.formDetail, nil
}

func (forms *v2Forms) cancelForm(w http.ResponseWriter, r *http.Request) {
	scope, formID, ok := forms.formPath(w, r)
	if !ok {
		return
	}
	var message *string
	for value := range formValues(r.URL.RawQuery, "message") {
		if message != nil {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "message", "Expected string"))
			return
		}
		message = &value
	}
	forms.writeSettlement(w, r, scope, formID, formState{Status: formCancelled, Message: message})
}

func (forms *v2Forms) replyForm(w http.ResponseWriter, r *http.Request) {
	scope, formID, ok := forms.formPath(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	payload, ok := readV2Payload(w, r, "formReply")
	if !ok {
		return
	}
	answer := payload["answer"].(map[string]any)
	forms.writeSettlement(w, r, scope, formID, formState{Status: formAnswered, Answer: &answer})
}

func (forms *v2Forms) writeSettlement(w http.ResponseWriter, r *http.Request, scope formScope, formID string, state formState) {
	if err := forms.settle(r.Context(), scope, formID, state, nil); err != nil {
		writeFormError(w, r, scope.sessionID, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (forms *v2Forms) settle(ctx context.Context, scope formScope, formID string, state formState, waiter chan<- formState) error {
	defer forms.writer.lockMutations()()
	if err := forms.checkOwner(ctx, scope); err != nil {
		return err
	}
	forms.mu.Lock()
	defer forms.mu.Unlock()
	now := time.Now()
	forms.prune(now)
	entry := forms.lookup(scope, formID)
	if entry == nil || waiter != nil && entry.done != waiter {
		return formNotFound(formID)
	}
	if entry.State.Status != formPending {
		return formFailure(http.StatusConflict, "FormAlreadySettledError", formID, "Form already settled: "+formID)
	}
	if state.Answer != nil {
		if invalid := validateFormAnswer(entry.Fields, *state.Answer); invalid != "" {
			return formFailure(http.StatusBadRequest, "FormInvalidAnswerError", formID, invalid)
		}
	}
	forms.finish(entry, state, now)
	return nil
}

// The caller holds the session mutation lock and has published session.deleted.
func (forms *v2Forms) sessionDeleted(sessionID, directory string) {
	forms.mu.Lock()
	defer forms.mu.Unlock()
	now := time.Now()
	forms.prune(now)
	if cache := forms.locations[directory]; cache != nil {
		for e := cache.entries.Front(); e != nil; e = e.Next() {
			entry := e.Value.(*formEntry)
			if entry.SessionID == sessionID && entry.State.Status == formPending {
				forms.finish(entry, formState{Status: formCancelled}, now)
			}
		}
	}
}

func (forms *v2Forms) finish(entry *formEntry, state formState, now time.Time) {
	entry.State = state
	entry.expires = now.Add(formRetention)
	forms.settled.PushBack(entry)
	forms.publishSettlement(entry, state, entry.directory)
	if entry.done != nil {
		entry.done <- state
	}
}

// The session mutation lock also orders cancellation before location.shutdown.
func (forms *v2Forms) evict(directory string) {
	forms.mu.Lock()
	defer forms.mu.Unlock()
	cache := forms.locations[directory]
	if cache == nil {
		return
	}
	for e := cache.entries.Front(); e != nil; e = e.Next() {
		entry := e.Value.(*formEntry)
		if entry.State.Status == formPending {
			forms.publishSettlement(entry, formState{Status: formCancelled}, "")
			if entry.done != nil {
				close(entry.done)
			}
		}
	}
	for e := forms.settled.Front(); e != nil; {
		next := e.Next()
		if e.Value.(*formEntry).directory == directory {
			forms.settled.Remove(e)
		}
		e = next
	}
	delete(forms.locations, directory)
}

func (forms *v2Forms) publishSettlement(entry *formEntry, state formState, directory string) {
	kind := "form.cancelled"
	if state.Status == formAnswered {
		kind = "form.replied"
	}
	forms.writer.events.publishVolatile(kind, directory, struct {
		ID        string          `json:"id"`
		SessionID string          `json:"sessionID"`
		Answer    *map[string]any `json:"answer,omitempty"`
	}{entry.ID, entry.SessionID, state.Answer})
}

func (forms *v2Forms) lookup(scope formScope, id string) *formEntry {
	cache := forms.locations[scope.directory]
	if cache == nil {
		return nil
	}
	entry := cache.lookup(id)
	if entry == nil || entry.SessionID != scope.sessionID {
		return nil
	}
	return entry
}

func (cache *formLocationCache) lookup(id string) *formEntry {
	e := cache.byID[id]
	if e == nil {
		return nil
	}
	cache.entries.MoveToBack(e)
	return e.Value.(*formEntry)
}

func (forms *v2Forms) prune(now time.Time) {
	for e := forms.settled.Front(); e != nil; e = forms.settled.Front() {
		entry := e.Value.(*formEntry)
		if now.Before(entry.expires) {
			break
		}
		cache := forms.locations[entry.directory]
		cache.entries.Remove(cache.byID[entry.ID])
		delete(cache.byID, entry.ID)
		if len(cache.byID) == 0 {
			delete(forms.locations, entry.directory)
		}
		forms.settled.Remove(e)
	}
}

func (forms *v2Forms) formPath(w http.ResponseWriter, r *http.Request) (formScope, string, bool) {
	scope, ok := forms.sessionScope(w, r)
	if !ok {
		return scope, "", false
	}
	formID, err := url.PathUnescape(chi.URLParam(r, "formID"))
	if err != nil || !utf8.ValidString(formID) {
		notFound(w, r)
		return scope, "", false
	}
	if !strings.HasPrefix(formID, "frm_") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "formID", `Expected a string starting with "frm_"`))
		return scope, "", false
	}
	return scope, formID, true
}

func (forms *v2Forms) sessionScope(w http.ResponseWriter, r *http.Request) (formScope, bool) {
	sessionID, err := url.PathUnescape(chi.URLParam(r, "sessionID"))
	if err != nil || !utf8.ValidString(sessionID) {
		notFound(w, r)
		return formScope{}, false
	}
	scope := formScope{sessionID: sessionID}
	switch {
	case sessionID == formGlobalSession:
		scope.directory = normalizeRequestedDirectory(requestDirectory(r, forms.writer.cwd))
	case !validSessionID(sessionID):
		writeInvalidSessionID(w)
		return scope, false
	default:
		owner, err := forms.writer.sessions.GetV2(r.Context(), sessionID)
		if err != nil {
			writeFormError(w, r, sessionID, err)
			return scope, false
		}
		scope.directory = owner.Directory
	}
	return scope, forms.checkLocation(w, r, scope.directory)
}

func (forms *v2Forms) checkOwner(ctx context.Context, scope formScope) error {
	if scope.sessionID == formGlobalSession {
		return nil
	}
	owner, err := forms.writer.sessions.GetV2(ctx, scope.sessionID)
	if err == nil && owner.Directory != scope.directory {
		return session.ErrNotFound
	}
	return err
}

func (forms *v2Forms) checkLocation(w http.ResponseWriter, r *http.Request, directory string) bool {
	absolute := resolveLocationPath(forms.writer.cwd, directory)
	if !validateWorkspaceDirectory(w, r, directory, absolute) {
		return false
	}
	holdLocation(r.Context(), absolute)
	return true
}

func formNotFound(id string) error {
	return formFailure(http.StatusNotFound, "FormNotFoundError", id, "Form not found: "+id)
}

func formFailure(status int, tag, id, message string) *formError {
	return &formError{status, struct {
		apiError
		ID string `json:"id"`
	}{apiError{Tag: tag, Message: message}, id}}
}

func writeFormError(w http.ResponseWriter, r *http.Request, sessionID string, err error) {
	var form *formError
	switch {
	case errors.Is(err, session.ErrNotFound):
		writeSessionNotFound(w, sessionID)
	case errors.As(err, &form):
		writeJSON(w, form.status, form.body)
	default:
		writeUnexpected(w, r, err)
	}
}
