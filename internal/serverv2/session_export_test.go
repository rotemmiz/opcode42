package serverv2

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/project"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

func TestSessionExportReturnsAllMessagesInTranscriptOrder(t *testing.T) {
	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sessions, history := session.NewStore(db), transcript.NewStore(db)
	info, err := sessions.Create(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(Options{
		Cwd: dir, Address: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)},
		Projects: project.NewCatalog(db), Sessions: sessions, Runs: runstate.New(), Transcript: history,
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(id, query string, status int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/api/experimental/session/"+id+"/export"+query, nil)
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request)
		if recorder.Code != status {
			t.Fatalf("HTTP %d, want %d: %s", recorder.Code, status, recorder.Body)
		}
		return recorder
	}
	decode := func(recorder *httptest.ResponseRecorder) sessionExport {
		t.Helper()
		var response dataResponse[sessionExport]
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data
	}
	if data := decode(call(info.ID, "", http.StatusOK)); data.Info.ID != info.ID || data.Messages == nil || len(data.Messages) != 0 {
		t.Fatalf("empty export: %+v", data)
	}
	call("invalid", "", http.StatusBadRequest)
	call("ses_missing", "", http.StatusNotFound)
	invalid := call(info.ID, "?sanitize=false&sanitize=true", http.StatusBadRequest)
	assertWriteJSON(t, invalid.Body.Bytes(), `{"_tag":"InvalidRequestError","message":"Expected \"true\" | \"false\"\n  at [\"sanitize\"]","kind":"Query"}`)

	var records []json.RawMessage
	for i := 201; i > 0; i-- {
		records = append(records, json.RawMessage(fmt.Sprintf(`{"id":"msg_%03d","type":"idle","time":{"created":%d},"outcome":"succeeded"}`, i, i)))
	}
	records = append(records,
		json.RawMessage(`{"id":"msg_user","type":"user","time":{"created":202},"text":"private request","files":[{"data":"aGVsbG8=","mime":"text/plain","source":{"type":"uri","uri":"file:///private.txt"},"name":"private.txt"}]}`),
		json.RawMessage(`{"id":"msg_assistant","type":"assistant","time":{"created":203,"completed":204},"agent":"build","model":{"id":"model","providerID":"provider"},"snapshot":{"start":"head","end":"tail","files":["file.txt"]},"content":[{"type":"text","text":"preserve this"},{"type":"tool","id":"call_write","name":"write","executed":false,"state":{"status":"completed","input":{"path":"private.txt"},"content":[{"type":"text","text":"wrote contents"}],"metadata":{"truncated":false}},"time":{"created":203}}]}`),
	)
	for _, record := range append(records,
		json.RawMessage(`{"id":"msg_pending_assistant","type":"assistant","time":{"created":204}}`),
		json.RawMessage(`{"id":"msg_pending_shell","type":"shell","status":"running"}`),
		json.RawMessage(`{"id":"msg_pending_compaction","type":"compaction","status":"running"}`),
	) {
		if err := history.AppendNative(t.Context(), info.ID, record); err != nil {
			t.Fatal(err)
		}
	}

	data := decode(call(info.ID, "?sanitize=false", http.StatusOK))
	if data.Info.Title == nil || *data.Info.Title != info.Title || data.Info.Location.Directory != info.Directory {
		t.Fatalf("exported info: %+v", data.Info)
	}
	if len(data.Messages) != len(records) {
		t.Fatalf("exported %d messages, want %d", len(data.Messages), len(records))
	}
	for i, record := range records {
		assertWriteJSON(t, data.Messages[i], string(record))
	}

	redacted := decode(call(info.ID, "?sanitize=true", http.StatusOK))
	if redacted.Info.Location.Directory != "/[redacted:session-directory:"+info.ID+"]" || redacted.Info.Title == nil || *redacted.Info.Title != "[redacted:session-title:"+info.ID+"]" {
		t.Fatalf("sanitized export info: %+v", redacted.Info)
	}
	if len(redacted.Messages) != len(records) {
		t.Fatalf("sanitized export has %d messages, want %d", len(redacted.Messages), len(records))
	}
	assertWriteJSON(t, redacted.Messages[len(records)-2], `{"id":"msg_user","type":"user","time":{"created":202},"text":"[redacted:text:msg_user]","files":[{"data":"","mime":"text/plain","source":{"type":"inline"},"name":"[redacted:file-name:0]"}]}`)
	assertWriteJSON(t, redacted.Messages[len(records)-1], `{"id":"msg_assistant","type":"assistant","time":{"created":203,"completed":204},"agent":"build","model":{"id":"model","providerID":"provider"},"snapshot":{"start":"head","end":"tail","files":["file.txt"]},"content":[{"type":"text","text":"[redacted:text:msg_assistant]"},{"type":"tool","id":"call_write","name":"write","executed":false,"state":{"status":"completed","input":{"redacted":"tool-input:msg_assistant"},"content":[{"type":"text","text":"[redacted:tool-output:msg_assistant]"}],"metadata":{"redacted":"tool-metadata:msg_assistant"}},"time":{"created":203}}]}`)
}
