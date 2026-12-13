package serverv2

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/transcript"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type gatedPromptProvider struct {
	started chan string
	release chan struct{}
}

func (provider *gatedPromptProvider) Resolve(context.Context, string, string, string, string, string) (v2provider.Selection, error) {
	return v2provider.Selection{
		Agent: "build", ProviderID: "fixture", ModelID: "scripted", WireModelID: "scripted", Provider: provider,
	}, nil
}

func (provider *gatedPromptProvider) Capability() llm.Capability {
	return llm.Capability{Streaming: true}
}

func (provider *gatedPromptProvider) Stream(ctx context.Context, request *llm.Request) (<-chan llm.Event, error) {
	last := request.Messages[len(request.Messages)-1]
	text := last.Content[0].Text
	provider.started <- text
	events := make(chan llm.Event, 2)
	if text == "held" {
		events <- llm.Event{Type: llm.EventTextDelta, Text: "partial"}
		go func() {
			<-ctx.Done()
			<-provider.release
			close(events)
		}()
	} else {
		events <- llm.Event{Type: llm.EventTextDelta, Text: "done: " + text}
		events <- llm.Event{Type: llm.EventStepFinish, Reason: "stop"}
		close(events)
	}
	return events, nil
}

func newPromptRuntimeServer(t *testing.T) (*Server, *gatedPromptProvider) {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	owner, stop := context.WithCancel(context.Background())
	provider := &gatedPromptProvider{started: make(chan string, 10), release: make(chan struct{})}
	handler, err := New(Options{
		Version: "test", Cwd: dir, Address: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4096},
		Projects: project.NewCatalog(db), Sessions: session.NewStore(db), Runs: runstate.New(),
		Transcript: transcript.NewStore(db), PromptContext: owner, PromptResolver: provider,
	})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop()
		select {
		case <-provider.release:
		default:
			close(provider.release)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := handler.Wait(ctx); err != nil {
			t.Error(err)
		}
	})
	return handler, provider
}

func callPromptAPI(t *testing.T, handler http.Handler, method, route, body string, status int) string {
	t.Helper()
	req := httptest.NewRequest(method, route, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != status {
		t.Fatalf("%s %s: got %d, want %d. %s", method, route, res.Code, status, res.Body.String())
	}
	return res.Body.String()
}

func waitPromptCall(t *testing.T, provider *gatedPromptProvider, expected string) {
	t.Helper()
	select {
	case actual := <-provider.started:
		if actual != expected {
			t.Fatalf("provider prompt = %q, want %q", actual, expected)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("provider did not receive %q", expected)
	}
}

func waitPromptIdle(t *testing.T, handler *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := handler.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedExecutionStopsAfterRecoveryLimit(t *testing.T) {
	handler, provider := newPromptRuntimeServer(t)
	const sid = "ses_recovery_limit"
	callPromptAPI(t, handler, "POST", "/api/session", `{"id":"ses_recovery_limit","title":"recovery"}`, http.StatusOK)
	store := handler.prompts.writer.sessions
	claim := session.V2ExecutionClaim{SessionID: sid, ID: "msg_abandoned", Attempts: maxExecutionRecoveryAttempts}
	started := time.Now().UnixMilli()
	if _, err := store.CommitV2TurnEvent(t.Context(), sid, session.V2TurnChange{Started: &started, Claim: &claim}); err != nil {
		t.Fatal(err)
	}
	if err := handler.prompts.recoverShellJobs(nil, true); err != nil {
		t.Fatal(err)
	}
	waitPromptIdle(t, handler)
	select {
	case text := <-provider.started:
		t.Fatalf("attempt limit unexpectedly started a model request: %s", text)
	default:
	}
	history := callPromptAPI(t, handler, "GET", "/api/session/"+sid+"/message", "", http.StatusOK)
	if !strings.Contains(history, `"outcome":"failed"`) || !strings.Contains(history, `"type":"aborted"`) ||
		!strings.Contains(history, "Execution was interrupted repeatedly and will not be resumed automatically.") {
		t.Fatalf("recovery limit did not settle the execution: %s", history)
	}
	if claim, err := store.GetV2ExecutionClaim(t.Context(), sid); err != nil || claim != nil {
		t.Fatalf("abandoned execution remained recoverable: %+v, %v", claim, err)
	}
}

func TestPromptAdmittedDuringInterruptStartsAfterCommit(t *testing.T) {
	handler, provider := newPromptRuntimeServer(t)
	const route = "/api/session/ses_wake"
	callPromptAPI(t, handler, "POST", "/api/session", `{"id":"ses_wake","title":"wake"}`, http.StatusOK)
	callPromptAPI(t, handler, "POST", route+"/prompt", `{"id":"msg_held","text":"held"}`, http.StatusOK)
	waitPromptCall(t, provider, "held")
	deadline := time.Now().Add(5 * time.Second)
	for handler.prompts.liveText("ses_wake").text != "partial" {
		if time.Now().After(deadline) {
			t.Fatal("first delta was not visible in live history")
		}
		time.Sleep(time.Millisecond)
	}
	callPromptAPI(t, handler, "POST", route+"/interrupt", "", http.StatusOK)
	callPromptAPI(t, handler, "POST", route+"/prompt", `{"id":"msg_next","text":"next"}`, http.StatusOK)
	close(provider.release)
	waitPromptCall(t, provider, "next")
	waitPromptIdle(t, handler)
	data := callPromptAPI(t, handler, "GET", route+"/message?order=asc", "", http.StatusOK)
	if !strings.Contains(data, `"text":"partial"`) || !strings.Contains(data, `"text":"done: next"`) {
		t.Fatalf("expected interrupted and new text in history: %s", data)
	}
}

func TestDeletedPromptCannotCommitToRecreatedSession(t *testing.T) {
	handler, provider := newPromptRuntimeServer(t)
	const route = "/api/session/ses_reuse"
	callPromptAPI(t, handler, "POST", "/api/session", `{"id":"ses_reuse","title":"original"}`, http.StatusOK)
	callPromptAPI(t, handler, "POST", route+"/prompt", `{"id":"msg_held","text":"held"}`, http.StatusOK)
	waitPromptCall(t, provider, "held")
	callPromptAPI(t, handler, "DELETE", route, "", http.StatusNoContent)
	if active := callPromptAPI(t, handler, "GET", "/api/session/active", "", http.StatusOK); active != `{"data":{}}` {
		t.Fatalf("deleted session still active: %s", active)
	}
	callPromptAPI(t, handler, "POST", "/api/session", `{"id":"ses_reuse","title":"replacement"}`, http.StatusOK)
	callPromptAPI(t, handler, "POST", route+"/prompt", `{"id":"msg_new","text":"new"}`, http.StatusOK)
	waitPromptCall(t, provider, "new")
	close(provider.release)
	waitPromptIdle(t, handler)
	data := callPromptAPI(t, handler, "GET", route+"/message?order=asc", "", http.StatusOK)
	if strings.Contains(data, `"msg_held"`) || strings.Contains(data, `"outcome":"interrupted"`) ||
		!strings.Contains(data, `"text":"done: new"`) {
		t.Fatalf("deleted worker affected the replacement history: %s", data)
	}
}

func TestIdleResumeDrainsSteeringBatchAndLeavesQueue(t *testing.T) {
	handler, provider := newPromptRuntimeServer(t)
	const route = "/api/session/ses_steer"
	callPromptAPI(t, handler, "POST", "/api/session", `{"id":"ses_steer","title":"steer"}`, http.StatusOK)
	for _, prompt := range []string{
		`{"id":"msg_queue","text":"queued","delivery":"queue","resume":false}`,
		`{"id":"msg_first","text":"first","resume":false}`,
		`{"id":"msg_second","text":"second","resume":false}`,
	} {
		callPromptAPI(t, handler, "POST", route+"/prompt", prompt, http.StatusOK)
	}
	result := callPromptAPI(t, handler, "POST", route+"/interrupt?resume=true", "", http.StatusOK)
	if result != `{"interrupted":false}` {
		t.Fatalf("idle resume returned %s", result)
	}
	waitPromptCall(t, provider, "first")
	waitPromptIdle(t, handler)
	select {
	case unexpected := <-provider.started:
		t.Fatalf("steering resume executed an additional provider call for %q", unexpected)
	default:
	}
	body := callPromptAPI(t, handler, "GET", route+"/inbox", "", http.StatusOK)
	var resultInbox dataResponse[[]session.InboxItem]
	if err := json.Unmarshal([]byte(body), &resultInbox); err != nil {
		t.Fatal(err)
	}
	if len(resultInbox.Data) != 1 || resultInbox.Data[0].ID != "msg_queue" {
		t.Fatalf("steering resume altered the queue: %s", body)
	}
}

func TestDirectShellNotificationWaitsForPromptAndSteersAsSynthetic(t *testing.T) {
	handler, provider := newPromptRuntimeServer(t)
	const sessionID = "ses_shell_notification"
	const route = "/api/session/" + sessionID
	callPromptAPI(t, handler, "POST", "/api/session", `{"id":"ses_shell_notification","title":"shell result"}`, http.StatusOK)
	item := session.InboxItem{
		ID: "msg_shell_notification", SessionID: sessionID, Type: "synthetic", Delivery: inboxSteer,
		Time:    session.InboxTime{Created: time.Now().UnixMilli()},
		Payload: json.RawMessage(`{"text":"Completed shell output","metadata":{"source":"shell"}}`),
	}
	if _, inserted, _, err := handler.prompts.writer.sessions.EnqueueV2(t.Context(), item); err != nil || !inserted {
		t.Fatalf("enqueue shell notification: inserted=%t, error %v", inserted, err)
	}
	if active := callPromptAPI(t, handler, "GET", "/api/session/active", "", http.StatusOK); active != `{"data":{}}` {
		t.Fatalf("an idle synthetic notification started execution: %s", active)
	}
	callPromptAPI(t, handler, "POST", route+"/prompt", `{"text":"Read the output"}`, http.StatusOK)
	waitPromptCall(t, provider, "[User]: Completed shell output\n\n[User]: Read the output")
	waitPromptIdle(t, handler)
	history := callPromptAPI(t, handler, "GET", route+"/message?order=asc", "", http.StatusOK)
	if !strings.Contains(history, `"type":"synthetic"`) || !strings.Contains(history, `"source":"shell"`) {
		t.Fatalf("notification lost native type or metadata: %s", history)
	}
}
