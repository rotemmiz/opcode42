package transcript

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/message"
)

func TestProjectLegacyUser(t *testing.T) {
	assertLegacyProjection(t, `{
		"id":"msg_legacy_user","sessionID":"ses_legacy","role":"user","time":{"created":100},
		"agent":"build","model":{"providerID":"local","modelID":"scripted","variant":"high"},"system":"legacy system"
	}`, []string{
		`{"type":"text","id":"prt_5","text":"First line\ncontinued"}`,
		`{"type":"text","id":"prt_1","text":"generated","synthetic":true}`,
		`{"type":"text","id":"prt_3","text":"hidden","ignored":true}`,
		`{"type":"text","id":"prt_4","text":""}`,
		`{"type":"text","id":"prt_2","text":"Second part"}`,
		`{"type":"file","mime":"image/png","filename":"one.png","url":"data:image/png;base64,AP9h"}`,
		`{"type":"file","mime":"text/plain","url":"data:text/plain,a%2Bb%2Fc%20%FF"}`,
		`{"type":"file","filename":"empty.txt","url":"data:,"}`,
		`{"type":"file","mime":"image/png","url":"https://example.invalid/remote.png"}`,
		`{"type":"file","mime":"image/png","url":"data:image/png;base64,invalid!"}`,
		`{"type":"file","mime":"image/png","url":"data:text/plain;base64,YQ=="}`,
		`{"type":"file","mime":"text/plain","url":"data:text/plain,%FA%ZZ"}`,
		`{"type":"subtask","description":"task","agent":"build","prompt":"prompt"}`,
		`{"type":"agent","name":"build"}`,
		`{"type":"compaction","auto":true}`,
	}, nil, `{
		"id":"msg_legacy_user","type":"user","time":{"created":100},
		"text":"First line\ncontinued\nSecond part",
		"files":[
			{"mime":"image/png","name":"one.png","source":{"type":"inline"},"data":"AP9h"},
			{"mime":"text/plain","source":{"type":"inline"},"data":"YStiL2Mg/w=="},
			{"mime":"text/plain;charset=US-ASCII","name":"empty.txt","source":{"type":"inline"},"data":""}
		]
	}`)
}

func TestProjectLegacyAssistant(t *testing.T) {
	assertLegacyProjection(t, `{
		"id":"msg_legacy_assistant","sessionID":"ses_legacy","role":"assistant","time":{"created":100,"completed":200},
		"agent":"build","modelID":"scripted","providerID":"local","variant":"high","finish":"tool-calls",
		"parentID":"msg_legacy_user","path":{"cwd":"/here","root":"/"},"structured":{"other":true},
		"cost":0.12,"tokens":{"total":29,"input":10,"output":11,"reasoning":2,"cache":{"read":4,"write":2}},
		"error":{"name":"APIError","data":{"message":"try again","statusCode":429,"responseBody":"upstream","isRetryable":true,"retryAfterMs":0}}
	}`, []string{
		`{"type":"step-start","snapshot":"step-start-sha"}`,
		`{"type":"reasoning","id":"prt_8","text":"Looking","time":{"start":101,"end":102},"metadata":{"provider":{"signature":"opaque"}}}`,
		`{"type":"tool","id":"prt_3","callID":"call_1","tool":"bash","state":{"status":"pending","input":{},"raw":"{\"cmd\":"}}`,
		`{"type":"text","id":"prt_7","text":"I found it","time":{"start":102,"end":103}}`,
		`{"type":"tool","id":"prt_4","callID":"call_2","tool":"running","state":{"status":"running","input":{"large":9007199254740993},"time":{"start":110}}}`,
		`{"type":"file","mime":"image/png","url":"data:image/png;base64,AP9h"}`,
		`{"type":"tool","id":"prt_2","callID":"call_3","tool":"successful","metadata":{"providerExecuted":true,"vendor":{"secret":"opaque"}},"state":{
			"status":"completed","input":{"cmd":"go"},"output":"stdout\n","title":"display label","metadata":{"exit":0},"time":{"start":111,"end":123,"compacted":130},
			"attachments":[{"url":"https://example.invalid/file","mime":"image/png","filename":"example.png"},{"url":"data:text/plain,y","mime":"text/plain"}]
		}}`,
		`{"type":"tool","id":"prt_1","callID":"call_4","tool":"failed","metadata":{"providerExecuted":false},"state":{
			"status":"error","input":null,"error":"tool aborted","metadata":{"interrupted":true,"output":"partial"},"time":{"start":112,"end":124}
		}}`,
		`{"type":"text","id":"prt_6","text":"generated","synthetic":true}`,
		`{"type":"text","id":"prt_5","text":"hidden","ignored":true}`,
		`{"type":"step-finish","reason":"stop"}`,
		`{"type":"patch","hash":"patch-sha","files":["file.txt"]}`,
		`{"type":"retry","attempt":1,"error":{"name":"APIError","data":{"message":"failure"}},"time":{"created":130}}`,
	}, map[string]int64{"prt_3": 105, "prt_4": 106, "prt_2": 107, "prt_1": 108}, `{
		"id":"msg_legacy_assistant","type":"assistant","time":{"created":100,"completed":200},
		"agent":"build","model":{"id":"scripted","providerID":"local","variant":"high"},"finish":"tool-calls",
		"cost":0.12,"tokens":{"input":10,"output":11,"reasoning":2,"cache":{"read":4,"write":2}},
		"error":{"type":"APIError","message":"try again","status":429,"response":{"body":"upstream"},"retryAfterMs":0},
		"content":[
			{"type":"reasoning","text":"Looking","time":{"created":101,"completed":102}},
			{"type":"tool","id":"call_1","name":"bash","time":{"created":105},"state":{"status":"error","input":{},
				"error":{"type":"tool.interrupted","message":"Tool execution was interrupted before V2 migration"}}},
			{"type":"text","text":"I found it"},
			{"type":"tool","id":"call_2","name":"running","time":{"created":110},
				"state":{"status":"error","input":{"large":9007199254740993},
					"error":{"type":"tool.interrupted","message":"Tool execution was interrupted before V2 migration"}}},
			{"type":"tool","id":"call_3","name":"successful","executed":true,"time":{"created":107,"ran":111,"completed":123},
				"state":{"status":"completed","input":{"cmd":"go"},"metadata":{"exit":0},"content":[
					{"type":"text","text":"stdout\n"},
					{"type":"file","uri":"https://example.invalid/file","mime":"image/png","name":"example.png"},
					{"type":"file","uri":"data:text/plain,y","mime":"text/plain"}
				]}},
			{"type":"tool","id":"call_4","name":"failed","executed":false,"time":{"created":108,"ran":112,"completed":124},
				"state":{"status":"error","input":{},"metadata":{"interrupted":true,"output":"partial"},
					"error":{"type":"ToolError","message":"tool aborted"},"content":[{"type":"text","text":"partial"}]}}
		]
	}`)
}

func TestProjectLegacyMinimalRows(t *testing.T) {
	t.Run("user", func(t *testing.T) {
		assertLegacyProjection(t, `{"id":"msg_minimal_user","role":"user","time":{"created":100}}`, nil, nil,
			`{"id":"msg_minimal_user","type":"user","time":{"created":100},"text":""}`)
	})
	t.Run("assistant", func(t *testing.T) {
		assertLegacyProjection(t, `{
			"id":"msg_minimal_assistant","role":"assistant","time":{"created":100},
			"finish":"other","error":{"name":"MessageOutputLengthError","data":{"statusCode":700,"retryAfterMs":2.5}}
		}`, nil, nil, `{
			"id":"msg_minimal_assistant","type":"assistant","time":{"created":100},"agent":"","model":{"id":"","providerID":""},
			"content":[],"cost":0,"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},
			"error":{"type":"MessageOutputLengthError","message":""}
		}`)
	})
	t.Run("empty tool output", func(t *testing.T) {
		assertLegacyProjection(t, `{"id":"msg_empty_tool","role":"assistant","time":{"created":100}}`, []string{
			`{"type":"tool","id":"prt_empty","callID":"empty","tool":"empty","state":{"status":"completed","output":"","time":{"start":110,"end":111}}}`,
		}, map[string]int64{"prt_empty": 109}, `{
			"id":"msg_empty_tool","type":"assistant","time":{"created":100},"agent":"","model":{"id":"","providerID":""},
			"cost":0,"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},
			"content":[{"type":"tool","id":"empty","name":"empty","time":{"created":109,"ran":110,"completed":111},
				"state":{"status":"completed","input":{},"content":[{"type":"text","text":""}]}}]
		}`)
	})
}

func TestProjectLegacyRejectsUnrepresentableToolState(t *testing.T) {
	tests := []struct {
		name      string
		state     string
		wantError string
	}{
		{"unsupported", `{"status":"retry"}`, `unsupported legacy tool status "retry"`},
		{"no timestamp", `{"status":"pending","raw":"{"}`, "missing tool creation time"},
		{"no timestamp despite run time", `{"status":"running","time":{"start":110}}`, "missing tool creation time"},
		{"completion without recorded output", `{"status":"completed","time":{"start":110}}`, "completed tool has no result content"},
		{"failure without recorded error", `{"status":"error","time":{"start":110}}`, "failed tool has no error text"},
		{"invalid input", `{"status":"running","input":[1],"time":{"start":110}}`, "tool input must be an object"},
		{"invalid metadata", `{"status":"running","metadata":"string","time":{"start":110}}`, "tool metadata must be an object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			legacy := readLegacyMessage(t, `{"id":"msg_invalid","role":"assistant"}`, []string{
				`{"type":"tool","id":"prt_invalid","callID":"call_invalid","tool":"test","state":` + tt.state + `}`,
			})
			_, err := ProjectLegacy(legacy, nil)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) || !strings.Contains(err.Error(), "prt_invalid") {
				t.Fatalf("ProjectLegacy error = %v, want tool identity and %q", err, tt.wantError)
			}
		})
	}
}

func assertLegacyProjection(t *testing.T, info string, parts []string, partTimes map[string]int64, want string) {
	t.Helper()
	got, err := ProjectLegacy(readLegacyMessage(t, info, parts), partTimes)
	if err != nil {
		t.Fatal(err)
	}
	readJSON := func(data []byte) any {
		t.Helper()
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			t.Fatalf("decode JSON %s: %v", data, err)
		}
		return value
	}
	if !reflect.DeepEqual(readJSON(got), readJSON([]byte(want))) {
		t.Fatalf("ProjectLegacy = %s\nwant %s", got, want)
	}
	t.Logf("projected message: %s", got)
}

func readLegacyMessage(t *testing.T, data string, parts []string) message.WithParts {
	t.Helper()
	info, err := message.UnmarshalInfo([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	legacy := message.WithParts{Info: info}
	for _, raw := range parts {
		part, err := message.UnmarshalPart([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		legacy.Parts = append(legacy.Parts, part)
	}
	return legacy
}
