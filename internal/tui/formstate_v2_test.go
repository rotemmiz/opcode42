package tui

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestFormStateV2ScopingAndDefaults(t *testing.T) {
	var form openv2.Form
	err := json.Unmarshal([]byte(`{
		"id":"form", "sessionID":"owner", "state":{"status":"pending"},
		"fields":[
			{"key":"scope","type":"string","hidden":true,"default":"owner","required":true},
			{"key":"mode","type":"string","options":[{"value":"quick"},{"value":"custom"}],"default":"quick"},
			{"key":"count","type":"integer","required":true,"minimum":1,"maximum":5,
			 "when":[{"key":"mode","op":"eq","value":"custom"}]},
			{"key":"notify","type":"boolean","default":false,
			 "when":[{"key":"count","op":"neq","value":1}]},
			{"key":"surfaces","type":"multiselect","options":[{"value":"android"}],"custom":true,
			 "minItems":2,"when":[{"key":"notify","op":"eq","value":false}]}
		]
	}`), &form)
	if err != nil {
		t.Fatal(err)
	}
	state := newFormStateV2(form)
	visible := func(want ...string) {
		t.Helper()
		var keys []string
		for _, field := range state.VisibleFields() {
			keys = append(keys, field.Key)
		}
		if !slices.Equal(keys, want) {
			t.Fatalf("visible fields = %v, want %v", keys, want)
		}
	}
	quick := map[string]any{"scope": "owner", "mode": "quick"}
	visible("mode")
	assertFormAnswerV2(t, state, quick)
	for _, key := range []string{"unknown", "scope", "count"} {
		if err := state.Set(key, "stale"); err == nil {
			t.Errorf("accepted an edit to %s", key)
		}
		if _, ok := state.Value(key); ok {
			t.Errorf("exposed a value for %s", key)
		}
	}
	setFormValueV2(t, state, "mode", "custom")
	visible("mode", "count")
	assertFormErrorV2(t, state, "count")
	setFormValueV2(t, state, "count", "2")
	visible("mode", "count", "notify", "surfaces")
	options := []string{"android", "desktop", "android"}
	setFormValueV2(t, state, "surfaces", options)
	options[0] = "mutated input"
	value, ok := state.Value("surfaces")
	if !ok {
		t.Fatal("missing active selections")
	}
	value.([]string)[0] = "mutated read"
	custom := map[string]any{
		"scope": "owner", "mode": "custom", "count": int64(2),
		"notify": false, "surfaces": []string{"android", "desktop"},
	}
	assertFormAnswerV2(t, state, custom)
	setFormValueV2(t, state, "count", "9")
	visible("mode", "count")
	assertFormErrorV2(t, state, "count")
	setFormValueV2(t, state, "mode", "quick")
	visible("mode")
	assertFormAnswerV2(t, state, quick)
	setFormValueV2(t, state, "mode", "custom")
	setFormValueV2(t, state, "count", "2")
	assertFormAnswerV2(t, state, custom)
	setFormValueV2(t, state, "mode", "invented option")
	assertFormErrorV2(t, state, "mode")
	assertFormAnswerV2(t, newFormStateV2(form), quick)
}

func TestFormStateV2TypedValues(t *testing.T) {
	minimum, maximum := 0.0, 5.5
	state := newFormStateV2(openv2.Form{Fields: []openv2.FormField{
		{Key: "number", Type: "number", Required: true, Minimum: &minimum, Maximum: &maximum, Default: json.RawMessage("1.5")},
		{Key: "integer", Type: "integer", Default: json.RawMessage("9007199254740993")},
		{Key: "external", Type: "external", URL: "https://example.invalid/review"},
		{Key: "email", Type: "string", Format: "email"},
	}})
	assertFormErrorV2(t, state, "external")
	setFormValueV2(t, state, "external", false)
	assertFormErrorV2(t, state, "external")
	setFormValueV2(t, state, "external", true)
	assertFormAnswerV2(t, state, map[string]any{"number": 1.5, "integer": int64(9007199254740993), "external": true})
	for _, value := range []any{"NaN", "1e999", math.Inf(1), "6", "-1"} {
		setFormValueV2(t, state, "number", value)
		assertFormErrorV2(t, state, "number")
	}
	setFormValueV2(t, state, "number", "5.5")
	for _, value := range []any{"2.1", "9007199254740992.5", "1e-400"} {
		setFormValueV2(t, state, "integer", value)
		assertFormErrorV2(t, state, "integer")
	}
	setFormValueV2(t, state, "integer", "2.00")
	setFormValueV2(t, state, "email", "not an address")
	assertFormErrorV2(t, state, "email")
	setFormValueV2(t, state, "email", "review@example.invalid")
	assertFormAnswerV2(t, state, map[string]any{
		"number": 5.5, "integer": int64(2), "external": true, "email": "review@example.invalid",
	})
	setFormValueV2(t, state, "integer", "")
	setFormValueV2(t, state, "email", nil)
	assertFormAnswerV2(t, state, map[string]any{"number": 5.5, "external": true})
}

func TestFormStateV2MultiselectRules(t *testing.T) {
	minItems, maxItems := 2, 2
	state := newFormStateV2(openv2.Form{Fields: []openv2.FormField{{
		Key: "choices", Type: "multiselect", Required: true, MinItems: &minItems, MaxItems: &maxItems,
		Options: []openv2.FormOption{{Value: "one"}, {Value: "two"}, {Value: "three"}},
		Default: json.RawMessage(`["one","two"]`),
	}}})
	assertFormAnswerV2(t, state, map[string]any{"choices": []string{"one", "two"}})
	for _, value := range [][]string{{"one", "one"}, {"one", "other"}, {"one", "two", "three"}} {
		setFormValueV2(t, state, "choices", value)
		assertFormErrorV2(t, state, "choices")
	}
}

func setFormValueV2(t *testing.T, state *formStateV2, key string, value any) {
	t.Helper()
	if err := state.Set(key, value); err != nil {
		t.Fatal(err)
	}
}

func assertFormAnswerV2(t *testing.T, state *formStateV2, want map[string]any) {
	t.Helper()
	got, err := state.Answer()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("answer = %#v, err = %v, want %#v", got, err, want)
	}
}

func assertFormErrorV2(t *testing.T, state *formStateV2, key string) {
	t.Helper()
	answer, err := state.Answer()
	var field *formFieldError
	if answer != nil || !errors.As(err, &field) || field.Key != key {
		t.Fatalf("answer = %#v, err = %v, want field error for %q", answer, err, key)
	}
}
