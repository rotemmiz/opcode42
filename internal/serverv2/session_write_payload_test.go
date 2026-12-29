package serverv2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestReadCreatePayload(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/api/session", strings.NewReader(`{
		"id":"ses", "parentID":null, "TITLE":"ignored", "title":"", "agent":"agent",
		"model":{"id":"model","providerID":"provider","extra":"ignored"},
		"location":{"directory":"/repo","extra":"ignored"},
		"metadata":{"IP":"case preserved","nested":[null,{"x":1}]},
		"permissions":[{"action":"read","resource":"*","effect":"ask","extra":"ignored"}]
	}`))
	payload, invalid := readCreatePayload(request)
	if invalid != nil {
		t.Fatal(invalid.Message)
	}
	if payload.ID == nil || *payload.ID != "ses" || payload.ParentID != nil ||
		payload.Title == nil || *payload.Title != "" || payload.Agent == nil || *payload.Agent != "agent" {
		t.Fatalf("create payload identity = %+v", payload)
	}
	if payload.Model == nil || *payload.Model != (writeModel{ID: "model", ProviderID: "provider"}) ||
		payload.Location == nil || payload.Location.Directory != "/repo" {
		t.Fatalf("model = %+v, location = %+v", payload.Model, payload.Location)
	}
	assertWriteJSON(t, payload.Metadata, `{"IP":"case preserved","nested":[null,{"x":1}]}`)
	assertWriteJSON(t, payload.Permissions, `[{"action":"read","resource":"*","effect":"ask"}]`)

	request = httptest.NewRequest(http.MethodPost, "/api/session", strings.NewReader(`{
		"id":null,"parentID":null,"title":null,"agent":null,
		"model":null,"location":null,"metadata":null,"permissions":null
	}`))
	payload, invalid = readCreatePayload(request)
	if invalid != nil || !reflect.DeepEqual(payload, createPayload{}) {
		t.Fatalf("explicit nulls produced %+v, error %+v", payload, invalid)
	}
}

func TestSessionWritePayloadErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"empty", "", "Expected object"},
		{"null", "null", "Expected object"},
		{"array", "[]", "Expected object"},
		{"multiple values", "{} {}", "Expected a valid JSON body"},
		{"whitespace", " ", "Expected a valid JSON body"},
		{"broken JSON", `{"title":`, "Expected a valid JSON body"},
		{"ID prefix", `{"id":"bad","title":1}`, "Expected a string starting with \"ses\"\n  at [\"id\"]"},
		{"ID type", `{"id":1}`, "Expected Session.ID | null\n  at [\"id\"]"},
		{"title type", `{"title":1}`, "Expected string | null\n  at [\"title\"]"},
		{"invalid metadata", `{"metadata":[]}`, "Expected Session.Metadata | null\n  at [\"metadata\"]"},
		{"missing model ID", `{"model":{"providerID":"p"}}`, "Missing key\n  at [\"model\"][\"id\"]"},
		{"case-sensitive model key", `{"model":{"ID":"m","providerID":"p"}}`, "Missing key\n  at [\"model\"][\"id\"]"},
		{"null variant", `{"model":{"id":"m","providerID":"p","variant":null}}`, "Expected string\n  at [\"model\"][\"variant\"]"},
		{"invalid permission", `{"permissions":[{"action":"a","resource":"*","effect":"invalid"}]}`, "Expected Permission.Effect\n  at [\"permissions\"][0][\"effect\"]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/session", strings.NewReader(tc.body))
			_, invalid := readCreatePayload(r)
			assertWritePayloadError(t, invalid, tc.want)
		})
	}

	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"missing info", `{}`, "Missing key\n  at [\"info\"]"},
		{"null title", importPayloadBody(`"title":null`, ""), "Expected string\n  at [\"info\"][\"title\"]"},
		{"wrong message ID prefix", importPayloadBody("", `{"id":"msg","time":{"created":1},"type":"user","text":"one"}`),
			"Expected a string starting with \"msg_\"\n  at [\"messages\"][0][\"id\"]"},
		{"missing message text", importPayloadBody("", `{"id":"msg_test","time":{"created":1},"type":"user"}`),
			"Missing key\n  at [\"messages\"][0][\"text\"]"},
		{"wrong message type", importPayloadBody("", `{"id":"msg_test","time":{"created":1},"type":"bad"}`),
			"Expected Session.Message.Info\n  at [\"messages\"][0]"},
		{"null previous location", importPayloadBody("", `{"id":"msg_test","time":{"created":1},"type":"location-switched","location":{"directory":"/new"},"previous":null}`),
			"Expected object | undefined\n  at [\"messages\"][0][\"previous\"]"},
		{"nonfinite cost", strings.Replace(importPayloadBody("", ""), `"cost":1.25`, `"cost":1e999`, 1),
			"Expected a finite number\n  at [\"info\"][\"cost\"]"},
		{"empty completed tool contents", importPayloadBody("", `{"id":"msg_test","time":{"created":1},"type":"assistant","agent":"build","model":{"id":"m","providerID":"p"},"content":[{"type":"tool","id":"tool","name":"name","time":{"created":1},"state":{"status":"completed","input":{},"content":[]}}]}`),
			"Missing key\n  at [\"messages\"][0][\"content\"][0][\"state\"][\"content\"][0]"},
		{"secondary discriminator without a known message type", importPayloadBody("", `{"id":"msg_test","time":{"created":1},"type":"unknown","status":"completed"}`),
			"Expected Session.Message.Info\n  at [\"messages\"][0]"},
		{"invalid base64 attachment", importPayloadBody("", `{"id":"msg_test","time":{"created":1},"type":"user","text":"one",
			"files":[{"data":"invalid!","mime":"text/plain","source":{"type":"inline"}}]}`),
			"Expected a string matching the RegExp ^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$\n  at [\"messages\"][0][\"files\"][0][\"data\"]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/experimental/session/import", strings.NewReader(tc.body))
			_, invalid, err := readImportPayload(r)
			if err != nil {
				t.Fatal(err)
			}
			assertWritePayloadError(t, invalid, tc.want)
		})
	}
}

func TestReadImportPayloadMessageUnion(t *testing.T) {
	fields := []string{
		`"type":"agent-switched","agent":"build","previous":"plan"`,
		`"type":"model-switched","model":{"id":"model","providerID":"provider","variant":"fast"}`,
		`"type":"location-switched","location":{"directory":"/new"},"projectID":"new","previous":{"location":{"directory":"/old"},"projectID":"old"}`,
		`"type":"user","text":"query"`,
		`"type":"synthetic","text":"synthetic","description":"keep this member"`,
		`"type":"system","text":"system"`,
		`"type":"skill","skill":"skill","name":"Skill","text":"instructions"`,
		`"type":"shell","shellID":"sh_cmd","command":"echo hi","status":"exited","exit":"NaN"`,
		`"type":"assistant","agent":"build","model":{"id":"model","providerID":"provider"},"content":[{"type":"text","text":"answer"},{"type":"reasoning","text":"reasoning"},{"type":"tool","id":"tool","name":"tool","time":{"created":1},"state":{"status":"completed","input":{},"content":[{"type":"text","text":"result"}]}}]`,
		`"type":"compaction","status":"running","reason":"auto","summary":""`,
		`"type":"compaction","status":"completed","reason":"manual","summary":"summary"`,
		`"type":"compaction","status":"failed","reason":"manual","error":{"type":"oops","message":"failed"}`,
		`"type":"idle","outcome":"succeeded"`,
	}
	messages := make([]string, 0, len(fields))
	for _, field := range fields {
		messages = append(messages, `{"id":"msg_test","time":{"created":1.25,"unknown":42},"unknown":42,`+field+`}`)
	}
	body := importPayloadBody(`"title":"","fork":{"sessionID":"ses_parent","boundary":{"type":"through","messageID":"msg_fork","extra":1}},
		"revert":{"messageID":"msg_reverted"},"metadata":{"Nested":{"extra":2}},"permissions":[],"outcome":"succeeded"`, strings.Join(messages, ","))
	r := httptest.NewRequest(http.MethodPost, "/api/experimental/session/import", strings.NewReader(body))
	payload, invalid, err := readImportPayload(r)
	if err != nil {
		t.Fatal(err)
	}
	if invalid != nil {
		t.Fatal(invalid.Message)
	}
	info := payload.Info
	if payload.Location != nil || info.Location.Directory != "/source" || info.ProjectID != "source" ||
		info.Title == nil || *info.Title != "" || info.Cost != 1.25 || info.Tokens.Cache.Write != 5 ||
		info.Time.Created != 1 || info.Time.Archived == nil || *info.Time.Archived != 3 {
		t.Fatalf("decoded import info = %+v, location = %+v", info, payload.Location)
	}
	assertWriteJSON(t, info.Fork, `{"sessionID":"ses_parent","boundary":{"type":"through","messageID":"msg_fork"}}`)
	assertWriteJSON(t, info.Revert, `{"messageID":"msg_reverted"}`)
	assertWriteJSON(t, info.Metadata, `{"Nested":{"extra":2}}`)
	assertWriteJSON(t, info.Permissions, `[]`)
	if len(payload.Messages) != len(fields) {
		t.Fatalf("decoded %d messages, wanted %d", len(payload.Messages), len(fields))
	}
	for i, msg := range payload.Messages {
		assertWriteJSON(t, msg, `{"id":"msg_test","time":{"created":1},`+fields[i]+`}`)
	}
}

func TestReadImportPayloadLegacyAliases(t *testing.T) {
	body := importPayloadBody("", `{
		"id":"msg_old_assistant","type":"assistant","time":{"created":1},"agent":"build",
		"model":{"id":"model","providerID":"provider"},
		"providerState":{"provider":"ignored"},"native":{"provider":"current"},
		"content":[
			{"type":"text","text":"response","state":{"old":"text"}},
			{"type":"reasoning","text":"reasoning","state":{"old":"reasoning"}},
			{"type":"tool","id":"tool","name":"tool","time":{"created":1},"state":{"status":"running","input":{},"metadata":{}},
			 "providerState":{"input":"preserved","shared":"original"},"providerResultState":{"result":"preserved","shared":"result"}}
		]
	},{
		"id":"msg_old_compaction","type":"compaction","time":{"created":2},"status":"completed",
		"reason":"auto","summary":"summary","recent":"retained text","metadata":{"keep":true},
		"providerState":{"replaced":"native state"},
		"providerContext":{"messages":[{"role":"user","content":[
			{"type":"media","mediaType":"image/png","data":"raw","extra":1},
			{"type":"media","media":{"source":{"type":"uri","uri":"file:///already-new"}}}
		]}]}
	}`)
	r := httptest.NewRequest(http.MethodPost, "/api/experimental/session/import", strings.NewReader(body))
	payload, invalid, err := readImportPayload(r)
	if err != nil {
		t.Fatal(err)
	}
	if invalid != nil {
		t.Fatal(invalid.Message)
	}
	assertWriteJSON(t, payload.Messages[0], `{
		"id":"msg_old_assistant","type":"assistant","time":{"created":1},"agent":"build",
		"model":{"id":"model","providerID":"provider"},"native":{"provider":"current"},
		"content":[
			{"type":"text","text":"response","native":{"old":"text"}},
			{"type":"reasoning","text":"reasoning","native":{"old":"reasoning"}},
			{"type":"tool","id":"tool","name":"tool","time":{"created":1},"state":{"status":"running","input":{},"metadata":{}},
			 "native":{"input":"preserved","result":"preserved","shared":"result"}}
		]
	}`)
	assertWriteJSON(t, payload.Messages[1], `{
		"id":"msg_old_compaction","type":"compaction","time":{"created":2},"status":"completed",
		"reason":"auto","summary":"summary","metadata":{"keep":true,"recent":"retained text"},
		"native":{"messages":[{"role":"user","content":[
			{"type":"media","media":{"source":{"type":"base64","data":"raw","mediaType":"image/png"}},"extra":1},
			{"type":"media","media":{"source":{"type":"uri","uri":"file:///already-new"}}}
		]}]}
	}`)
}

func importPayloadBody(infoFields, messages string) string {
	if infoFields != "" {
		infoFields = "," + infoFields
	}
	return `{"info":{"id":"ses_import","projectID":"source","location":{"directory":"/source"},
		"cost":1.25,"tokens":{"input":1,"output":2,"reasoning":3,"cache":{"read":4,"write":5}},
		"time":{"created":1.25,"updated":2.25,"archived":3.25}` + infoFields + `},
		"messages":[` + messages + `],"location":null}`
}

func assertWritePayloadError(t *testing.T, invalid *invalidRequestError, message string) {
	t.Helper()
	if invalid == nil || invalid.Tag != "InvalidRequestError" || invalid.Kind != "Payload" || invalid.Message != message {
		t.Fatalf("invalid response = %+v, want Payload error %q", invalid, message)
	}
}

func assertWriteJSON(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var gotJSON, wantJSON any
	if err := json.Unmarshal(got, &gotJSON); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotJSON, wantJSON) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestReadImportPayloadClipsOnlyDeclaredTimestamps(t *testing.T) {
	body := `{
		"info":{
			"id":"ses_epoch","projectID":"source","location":{"directory":"/source"},
			"cost":0.125,"tokens":{"input":0.375,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},
			"time":{"created":-8640000000000000,"updated":8640000000000000,"busy":-0.875,
				"idle":1.875,"viewed":-2.75,"archived":3.25},
			"metadata":{"time":{"created":8640000000000001}}
		},
		"messages":[{
			"id":"msg_assistant","type":"assistant","agent":"build","model":{"id":"m","providerID":"p"},
			"time":{"created":-2.875,"firstToken":1.75,"streamed":-0.5,"completed":5.875},
			"retry":{"attempt":1,"at":-3.25,"error":{"type":"retry","message":"retry"}},
			"cost":0.125,"tokens":{"input":0.375,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},
			"content":[
				{"type":"reasoning","text":"transcript","time":{"created":1.125,"completed":-1.75}},
				{"type":"text","text":"complete","time":{"created":8640000000000001},"native":{"time":{"created":0.875}}},
				{"type":"tool","id":"x","name":"lookup","time":{"created":1.75,"ran":-2.25,"completed":3.75},
					"state":{"status":"completed","input":{"time":{"created":8.75}},"content":[{"type":"text","text":"ok"}],
						"metadata":{"result":{"time":{"created":-123.625}}}}}
			]
		}]
	}`
	r := httptest.NewRequest(http.MethodPost, "/api/experimental/session/import", strings.NewReader(body))
	payload, invalid, err := readImportPayload(r)
	if err != nil || invalid != nil {
		t.Fatalf("read import payload got %v, %v", err, invalid)
	}
	time := payload.Info.Time
	if time.Created != -maxEpochMillis || time.Updated != maxEpochMillis ||
		*time.Busy != 0 || *time.Idle != 1 || *time.Viewed != -2 || *time.Archived != 3 {
		t.Fatalf("clipped info time = %+v", time)
	}
	if payload.Info.Cost != 0.125 || payload.Info.Tokens.Input != 0.375 {
		t.Fatalf("session cost or usage lost precision: %v, %+v", payload.Info.Cost, payload.Info.Tokens)
	}
	assertWriteJSON(t, payload.Info.Metadata, `{"time":{"created":8640000000000001}}`)
	assertWriteJSON(t, payload.Messages[0], `{
		"id":"msg_assistant","type":"assistant","agent":"build","model":{"id":"m","providerID":"p"},
		"time":{"created":-2,"firstToken":1,"streamed":0,"completed":5},
		"retry":{"attempt":1,"at":-3,"error":{"type":"retry","message":"retry"}},
		"cost":0.125,"tokens":{"input":0.375,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},
		"content":[
			{"type":"reasoning","text":"transcript","time":{"created":1,"completed":-1}},
			{"type":"text","text":"complete","native":{"time":{"created":0.875}}},
			{"type":"tool","id":"x","name":"lookup","time":{"created":1,"ran":-2,"completed":3},
				"state":{"status":"completed","input":{"time":{"created":8.75}},"content":[{"type":"text","text":"ok"}],
					"metadata":{"result":{"time":{"created":-123.625}}}}}
		]
	}`)
}

func TestReadImportPayloadRejectsOutOfRangeTimestamps(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		path string
	}{
		{"source updated", strings.Replace(importPayloadBody("", ""), `"updated":2.25`, `"updated":8640000000000001`, 1),
			`["info"]["time"]["updated"]`},
		{"unused viewed", strings.Replace(importPayloadBody("", ""), `"archived":3.25`, `"viewed":-8640000000000001`, 1),
			`["info"]["time"]["viewed"]`},
		{"unsettled message", importPayloadBody("", `{"id":"msg_shell","type":"shell","shellID":"sh_fixture",
			"status":"running","command":"echo hi","time":{"created":-8640000000000001}}`),
			`["messages"][0]["time"]["created"]`},
		{"assistant reasoning part", importPayloadBody("", `{"id":"msg_assistant","type":"assistant","agent":"build",
			"model":{"id":"m","providerID":"p"},"time":{"created":0},
			"content":[{"type":"reasoning","text":"fixture","time":{"created":1,"completed":8640000000000001}}]}`),
			`["messages"][0]["content"][0]["time"]["completed"]`},
		{"assistant tool part", importPayloadBody("", `{"id":"msg_assistant","type":"assistant","agent":"build",
			"model":{"id":"m","providerID":"p"},"time":{"created":0},
			"content":[{"type":"tool","id":"tool","name":"tool","time":{"created":1,"ran":8640000000000001},
						"state":{"status":"streaming","input":"fixture"}}]}`),
			`["messages"][0]["content"][0]["time"]["ran"]`},
		{"assistant retry", importPayloadBody("", `{"id":"msg_assistant","type":"assistant","agent":"build",
			"model":{"id":"m","providerID":"p"},"time":{"created":0},"content":[],
			"retry":{"attempt":1,"at":-8640000000000001,"error":{"type":"retry","message":"retry"}}}`),
			`["messages"][0]["retry"]["at"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/experimental/session/import", strings.NewReader(tc.body))
			_, invalid, err := readImportPayload(r)
			if invalid != nil || err == nil || !strings.Contains(err.Error(), tc.path) {
				t.Fatalf("decode returned invalid %+v, %v, want out-of-range datetime at %s", invalid, err, tc.path)
			}
		})
	}
}

func TestReadImportPayloadReportsFirstDecodeIssue(t *testing.T) {
	badDate := func(body string) string {
		return strings.Replace(body, `"created":1.25`, `"created":8640000000000001`, 1)
	}
	const badDateMessage = `{"id":"msg_date","time":{"created":8640000000000001},"type":"user","text":"message"}`
	const badTextMessage = `{"id":"msg_text","time":{"created":1},"type":"user","text":1}`
	for _, tc := range []struct {
		name string
		body string
		want string
		path string
	}{
		{"cost before date", strings.Replace(badDate(importPayloadBody("", "")), `"cost":1.25`, `"cost":"bad"`, 1),
			"Expected Money.USD\n  at [\"info\"][\"cost\"]", ""},
		{"created before updated", strings.Replace(badDate(importPayloadBody("", "")), `"updated":2.25`, `"updated":"bad"`, 1),
			"", `["info"]["time"]["created"]`},
		{"date before title", badDate(importPayloadBody(`"title":1`, "")),
			"", `["info"]["time"]["created"]`},
		{"info date before bad message", badDate(importPayloadBody("", badTextMessage)),
			"", `["info"]["time"]["created"]`},
		{"message date before later bad message", importPayloadBody("", badDateMessage+","+badTextMessage),
			"", `["messages"][0]["time"]["created"]`},
		{"message date before bad text in same message", importPayloadBody("", strings.Replace(badDateMessage, `"text":"message"`, `"text":1`, 1)),
			"", `["messages"][0]["time"]["created"]`},
		{"info title before bad message date", importPayloadBody(`"title":1`, badDateMessage),
			"Expected string\n  at [\"info\"][\"title\"]", ""},
		{"bad message text before later message date", importPayloadBody("", badTextMessage+","+badDateMessage),
			"Expected string\n  at [\"messages\"][0][\"text\"]", ""},
		{"tool state before tool date", importPayloadBody("", `{"id":"msg_tool","type":"assistant","agent":"build",
			"model":{"id":"m","providerID":"p"},"time":{"created":1},"content":[
				{"type":"tool","id":"x","name":"lookup","time":{"created":1,"ran":8640000000000001},
					"state":{"status":"running","input":{}}}]}`),
			"Missing key\n  at [\"messages\"][0][\"content\"][0][\"state\"][\"metadata\"]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/experimental/session/import", strings.NewReader(tc.body))
			_, invalid, err := readImportPayload(r)
			if tc.path != "" {
				if invalid != nil || err == nil || !strings.Contains(err.Error(), tc.path) {
					t.Fatalf("decode returned invalid %+v, %v, want out-of-range datetime at %s", invalid, err, tc.path)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertWritePayloadError(t, invalid, tc.want)
		})
	}
}
