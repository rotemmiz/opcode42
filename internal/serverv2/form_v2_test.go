package serverv2

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNativeFormRoutes(t *testing.T) {
	handler, _ := newPromptRuntimeServer(t)
	call := func(method, route, body string, status int) string {
		t.Helper()
		return callPromptAPI(t, handler, method, route, body, status)
	}
	assert := func(got, want string) {
		t.Helper()
		assertWriteJSON(t, json.RawMessage(got), want)
	}

	const owner = "/api/session/ses_form_owner"
	const other = "/api/session/ses_form_other"
	const first = owner + "/form/frm_review"
	const followUp = owner + "/form/frm_follow_up"
	const input = `{"id":"frm_review","title":"Review","metadata":{},"fields":[{"key":"choice","type":"string","required":true,"options":[{"label":"Quick","value":"quick"},{"label":"Detailed","value":"detailed"}]},{"key":"count","type":"integer","required":true,"minimum":1,"when":[{"key":"choice","op":"eq","value":"detailed"}]}]}`

	assert(call(http.MethodGet, owner+"/form", "", http.StatusNotFound),
		`{"_tag":"SessionNotFoundError","sessionID":"ses_form_owner","message":"Session not found: ses_form_owner"}`)
	call(http.MethodPost, "/api/session", `{"id":"ses_form_owner","title":"Form owner"}`, http.StatusOK)
	call(http.MethodPost, "/api/session", `{"id":"ses_form_other","title":"Other session"}`, http.StatusOK)
	call(http.MethodPost, owner+"/form", input, http.StatusOK)
	assert(call(http.MethodPost, other+"/form", input, http.StatusConflict),
		`{"_tag":"ConflictError","resource":"frm_review","message":"Form already exists: frm_review"}`)
	assert(call(http.MethodGet, other+"/form/frm_review", "", http.StatusNotFound),
		`{"_tag":"FormNotFoundError","id":"frm_review","message":"Form not found: frm_review"}`)
	assert(call(http.MethodPost, first+"/reply", `{"answer":{"choice":"detailed","count":false}}`, http.StatusBadRequest),
		`{"_tag":"FormInvalidAnswerError","id":"frm_review","message":"Expected number for form field: count"}`)
	assert(call(http.MethodPost, first+"/reply", `{"answer":{"choice":"detailed"}}`, http.StatusBadRequest),
		`{"_tag":"FormInvalidAnswerError","id":"frm_review","message":"Missing required form field: count"}`)
	assert(call(http.MethodPost, first+"/reply", `{"answer":{"choice":"quick","count":2}}`, http.StatusBadRequest),
		`{"_tag":"FormInvalidAnswerError","id":"frm_review","message":"Form field is not active: count"}`)
	call(http.MethodPost, first+"/reply", `{"answer":{"choice":"detailed","count":2}}`, http.StatusNoContent)
	assert(call(http.MethodGet, owner+"/form", "", http.StatusOK), `{"data":[]}`)
	assert(call(http.MethodDelete, first, "", http.StatusConflict),
		`{"_tag":"FormAlreadySettledError","id":"frm_review","message":"Form already settled: frm_review"}`)

	call(http.MethodPost, owner+"/form", `{"id":"frm_follow_up","title":"Follow-up","fields":[{"key":"approve","type":"boolean"}]}`, http.StatusOK)
	call(http.MethodDelete, owner, "", http.StatusNoContent)
	call(http.MethodGet, followUp, "", http.StatusNotFound)
	call(http.MethodPost, "/api/session", `{"id":"ses_form_owner","title":"Recreated owner"}`, http.StatusOK)
	assert(call(http.MethodGet, followUp, "", http.StatusOK),
		`{"data":{"id":"frm_follow_up","sessionID":"ses_form_owner","title":"Follow-up","fields":[{"key":"approve","type":"boolean"}],"state":{"status":"cancelled"}}}`)
}

func TestNativeFormSettlementAndExpiry(t *testing.T) {
	feed := newEventFeed(nil)
	forms := newV2Forms(sessionWriter{events: feed, mutations: &sync.Mutex{}})
	listener := feed.subscribe(nil)
	t.Cleanup(func() { feed.unsubscribe(listener) })
	expectEvent := func(kind, directory string) {
		t.Helper()
		select {
		case frame := <-listener.frames:
			payload := bytes.TrimSpace(bytes.TrimPrefix(frame, []byte("data: ")))
			var event wireEvent
			if err := json.Unmarshal(payload, &event); err != nil {
				t.Fatal(err)
			}
			if event.Type != kind || event.Location == nil || event.Location.Directory != directory || event.Durable != nil {
				t.Fatalf("unexpected form event: %s", payload)
			}
		case <-t.Context().Done():
			t.Fatal("form event was not published")
		case <-time.After(time.Second):
			t.Fatal("form event was not published")
		}
	}
	scope := formScope{sessionID: formGlobalSession, directory: "/work"}
	second := formScope{sessionID: formGlobalSession, directory: "/other"}
	formID := "frm_location_local"
	input := formCreatePayload{ID: &formID, Title: "Status", Fields: []formField{{Key: "active", Type: "boolean"}}}
	oldWaiter := make(chan formState, 1)
	if _, err := forms.create(t.Context(), scope, input, oldWaiter); err != nil {
		t.Fatal(err)
	}
	expectEvent("form.created", scope.directory)
	if _, err := forms.create(t.Context(), second, input, nil); err != nil {
		t.Fatal(err)
	}
	expectEvent("form.created", second.directory)
	answer := map[string]any{}
	if err := forms.settle(t.Context(), scope, formID, formState{Status: formAnswered, Answer: &answer}, nil); err != nil {
		t.Fatal(err)
	}
	expectEvent("form.replied", scope.directory)
	if err := forms.settle(t.Context(), scope, formID, formState{Status: formCancelled}, nil); err == nil {
		t.Fatal("a second outcome settled the same form")
	}
	if len(listener.frames) != 0 {
		t.Fatal("a rejected outcome emitted a form event")
	}
	forms.mu.Lock()
	forms.prune(time.Now().Add(formRetention + time.Second))
	forms.mu.Unlock()
	if _, err := forms.detail(scope, formID); err == nil {
		t.Fatal("settled form survived its retention window")
	}
	if _, err := forms.create(t.Context(), scope, input, nil); err != nil {
		t.Fatal(err)
	}
	expectEvent("form.created", scope.directory)
	if err := forms.settle(t.Context(), scope, formID, formState{Status: formCancelled}, oldWaiter); err == nil {
		t.Fatal("a previous waiter cancelled the new form with the same ID")
	}
	entry, err := forms.detail(second, formID)
	if err != nil || entry.State.Status != formPending {
		t.Fatalf("sibling location's pending form = %#v, %v", entry, err)
	}
}

func TestNativeFormJavaScriptPattern(t *testing.T) {
	handler, _ := newPromptRuntimeServer(t)
	const forms = "/api/session/global/form"
	const pattern = `{"id":"frm_pattern","title":"Pattern","fields":[{"key":"value","type":"string","pattern":"^(?=prefix-)([a-z]+)-\\1$"}]}`
	callPromptAPI(t, handler, http.MethodPost, forms, pattern, http.StatusOK)
	reply := forms + "/frm_pattern/reply"
	got := callPromptAPI(t, handler, http.MethodPost, reply, `{"answer":{"value":"prefix-wrong"}}`, http.StatusBadRequest)
	if !strings.Contains(got, "Form field does not match pattern: value") {
		t.Fatal(got)
	}
	callPromptAPI(t, handler, http.MethodPost, reply, `{"answer":{"value":"prefix-prefix"}}`, http.StatusNoContent)
}

func TestNativeFormJSValidationBoundaries(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		valid   bool
	}{
		{`^.$`, false},
		{`^..$`, true},
		{`^😀$`, true},
		{`^\uD83D\uDE00$`, true},
		{`^[😀]$`, false},
	} {
		field := formField{Type: "string", Pattern: &tc.pattern}
		if got := field.validateString("😀") == ""; got != tc.valid {
			t.Errorf("pattern %q valid = %v, want %v", tc.pattern, got, tc.valid)
		}
	}
	for _, tc := range []struct {
		format string
		text   string
		valid  bool
	}{
		{"email", "x@example.com.", true},
		{"date-time", "2026-01-02t03:04:05z", true},
		{"date-time", "2026-02-30T03:04Z", true},
		{"date-time", "2026-02-28T24:00Z", true},
		{"date-time", "2026-02-28T24:01Z", false},
		{"date-time", " 2026-01-02 ", true},
		{"date", "2026-02-30", false},
	} {
		if got := validFormFormat(tc.format, tc.text); got != tc.valid {
			t.Errorf("%s %q valid = %v, want %v", tc.format, tc.text, got, tc.valid)
		}
	}
}
