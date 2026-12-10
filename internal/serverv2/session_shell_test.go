//go:build unix

package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

func sessionShellTestService(t *testing.T) (*sessionShellRoutes, *transcript.Store, string) {
	t.Helper()
	directory := permissionTestDirectory(t)
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"shell":"/bin/sh"}`)
	db, err := storage.Open(filepath.Join(directory, "session-shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	writer := sessionWriter{cwd: directory, projects: project.NewCatalog(db), sessions: session.NewStore(db), events: newEventFeed(nil), mutations: &sync.Mutex{}}
	shells, err := v2shell.NewManager(filepath.Join(directory, "output"), nil)
	if err != nil {
		t.Fatal(err)
	}
	routes := newSessionShellRoutes(writer, shells, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = routes.shutdown(ctx)
		_ = shells.Close(ctx)
	})
	row, err := writer.createSession(t.Context(), createPayload{})
	if err != nil {
		t.Fatal(err)
	}
	return routes, transcript.NewStore(db), row.ID
}

func TestSessionShellHTTPDisconnectDoesNotCancelCommand(t *testing.T) {
	routes, history, sessionID := sessionShellTestService(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "/api/session/"+sessionID+"/shell", strings.NewReader(`{"id":"msg_shell_disconnect","command":"sleep 0.1; printf finished"}`)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	mux := chi.NewRouter()
	mux.Post("/api/session/{sessionID}/shell", routes.execute)
	returned := make(chan struct{})
	go func() { mux.ServeHTTP(httptest.NewRecorder(), request); close(returned) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		unlock := routes.writer.lockMutations()
		started := len(routes.runs) > 0
		unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("command was not admitted")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("HTTP handler ignored disconnect")
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		unlock := routes.writer.lockMutations()
		finished := len(routes.runs) == 0
		unlock()
		if finished {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("disconnected shell did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	rows, err := history.List(t.Context(), sessionID, transcript.Filter{Order: "asc"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("history %v, %v", rows, err)
	}
	var record sessionShellRecord
	if err := json.Unmarshal(rows[0].Native, &record); err != nil {
		t.Fatal(err)
	}
	if record.Time.Completed == nil || record.Status != v2shell.Exited || !strings.Contains(string(rows[0].Native), "finished") {
		t.Fatalf("disconnected command not finalized: %+v", record)
	}
}

func TestSessionShellCommitsOneSyntheticNotification(t *testing.T) {
	routes, history, sessionID := sessionShellTestService(t)
	sub := routes.writer.events.subscribe(nil)
	defer routes.writer.events.unsubscribe(sub)
	messageID := "msg_shell_notification"
	command := "printf 'output\\n'; exit 7"
	run, err := routes.admit(t.Context(), sessionID, &messageID, command)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(5 * time.Second):
		t.Fatal("shell did not complete")
	}
	if run.err != nil {
		t.Fatal(run.err)
	}
	pending, err := routes.writer.sessions.ListInboxV2(t.Context(), sessionID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending results = %v, %v", pending, err)
	}
	item := pending[0]
	if item.Type != "synthetic" || item.Delivery != "steer" || item.SessionID != sessionID ||
		!strings.HasPrefix(item.ID, "msg_") || item.ID == messageID {
		t.Fatalf("unexpected synthetic receipt: %+v", item)
	}
	var payload struct {
		Text     string `json:"text"`
		Metadata struct {
			Source    string `json:"source"`
			ShellID   string `json:"shellID"`
			State     string `json:"state"`
			Truncated bool   `json:"truncated"`
			Exit      int    `json:"exit"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	want := "The following shell command was executed by the user:\n" +
		`<background-result kind="shell" id="` + run.record.ShellID + `" state="completed" command="` + command + "\">\n" +
		"output\n\n\nExit code: 7\n</background-result>"
	if payload.Text != want || payload.Metadata.Source != "shell" || payload.Metadata.ShellID != run.record.ShellID ||
		payload.Metadata.State != "completed" || payload.Metadata.Truncated || payload.Metadata.Exit != 7 {
		t.Fatalf("unexpected synthetic payload: %s", item.Payload)
	}
	for index, kind := range []string{"shell.created", "session.shell.started", "session.shell.ended", "session.inbox.enqueued"} {
		var event wireEvent
		select {
		case frame := <-sub.frames:
			raw := strings.TrimSpace(strings.TrimPrefix(string(frame), "data: "))
			if err := json.Unmarshal([]byte(raw), &event); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("missing %s", kind)
		}
		if event.Type != kind {
			t.Fatalf("event %d = %s, want %s", index, event.Type, kind)
		}
		if index > 0 && (event.Durable == nil || event.Durable.Seq != int64(index) || event.Durable.AggregateID != sessionID) {
			t.Fatalf("unexpected durable sequence for %s: %+v", kind, event.Durable)
		}
	}
	rows, err := history.List(t.Context(), sessionID, transcript.Filter{Order: "asc"})
	if err != nil || len(rows) != 1 || rows[0].ID != messageID {
		t.Fatalf("notification entered history before delivery: %v, %v", rows, err)
	}
	item.ID = "msg_shell_notification_retry"
	if end, enqueue, err := routes.writer.sessions.CompleteV2SessionShell(t.Context(), rows[0].Native, item); end != 0 || enqueue != 0 || err != nil {
		t.Fatalf("repeated completion produced a second notification: %d, %d, %v", end, enqueue, err)
	}
	if after, err := routes.writer.sessions.ListInboxV2(t.Context(), sessionID); err != nil || len(after) != 1 || after[0].ID != pending[0].ID {
		t.Fatalf("retry changed pending receipt: %v, %v", after, err)
	}
}

func TestSessionShellDeletionInvalidatesCompletionAndDuplicateCannotExecute(t *testing.T) {
	routes, history, sessionID := sessionShellTestService(t)
	identifier := "msg_shell_duplicate"
	first, err := routes.admit(t.Context(), sessionID, &identifier, "printf first")
	if err != nil {
		t.Fatal(err)
	}
	<-first.done
	marker := filepath.Join(routes.writer.cwd, "must-not-exist")
	if _, err := routes.admit(t.Context(), sessionID, &identifier, "printf duplicate > '"+marker+"'"); err == nil {
		t.Fatal("duplicate message was admitted")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("duplicate command executed: %v", err)
	}
	heldID := "msg_shell_deleted"
	held, err := routes.admit(t.Context(), sessionID, &heldID, "sleep 10")
	if err != nil {
		t.Fatal(err)
	}
	unlock := routes.writer.lockMutations()
	_, err = routes.writer.sessions.RemoveV2(t.Context(), sessionID)
	routes.forgetSession(sessionID)
	if removeErr := routes.shells.RemoveSession(t.Context(), sessionID); err == nil {
		err = removeErr
	}
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-held.done:
	case <-time.After(5 * time.Second):
		t.Fatal("deleted shell completion deadlocked")
	}
	rows, err := history.List(t.Context(), sessionID, transcript.Filter{Order: "asc"})
	if !errors.Is(err, transcript.ErrSessionNotFound) || len(rows) != 0 {
		t.Fatalf("deleted shell resurrected history: %v, %v", rows, err)
	}
}
