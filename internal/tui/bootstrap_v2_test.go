package tui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestNativeShellHistoryKeepsCompletedOutput(t *testing.T) {
	const body = `{"id":"msg_shell","time":{"created":123,"completed":456},"type":"shell","shellID":"sh_fixture","status":"exited","command":"echo output","exit":7,"output":{"output":"shell output\n","cursor":13,"size":13,"truncated":false}}`
	var row openv2.Message
	if err := json.Unmarshal([]byte(body), &row); err != nil {
		t.Fatal(err)
	}
	finished := nativeMessage("ses_shell", row)
	row.Status, row.Time.Completed, row.Output = "running", nil, nil
	earlier := nativeMessage("ses_shell", row)
	history := newStore().ingestNativePage("ses_shell", []wireWithParts{finished}, false)
	history = history.ingestNativePage("ses_shell", []wireWithParts{earlier}, false)
	parts := history.parts["msg_shell"]
	if len(parts) != 1 || parts[0].Tool != "shell" || !parts[0].Time.Done() {
		t.Fatalf("stale running shell replaced completed result: %+v", parts)
	}
	state, input := parseToolState(parts[0].State)
	if state.Output != "shell output\n" || state.Error != "Shell exited with status 7" || input.Command != "echo output" {
		t.Fatalf("durable shell details lost: %+v %+v", state, input)
	}
}

func TestNativeHistoryKeepsTranscriptOrderAcrossPagesAndLiveOutput(t *testing.T) {
	const session = "ses_order"
	user := wireWithParts{Info: Message{ID: "msg_z_user", Role: "user", Created: 20}}
	reply := wireWithParts{Info: Message{ID: "msg_a_reply", Role: "assistant", Created: 20}}
	older := wireWithParts{Info: Message{ID: "msg_older", Role: "assistant", Created: 30}}
	live := Message{ID: "msg_live", Role: "assistant", Created: 40}
	mirror := newStore()
	mirror.messages[session] = []Message{live}
	mirror = mirror.ingestNativePage(session, []wireWithParts{reply, user}, false)
	mirror = mirror.ingestNativePage(session, []wireWithParts{older}, true)
	mirror = mirror.ingestNativePage(session, []wireWithParts{reply, user, older}, false)
	want := []string{older.Info.ID, user.Info.ID, reply.Info.ID, live.ID}
	var got []string
	for _, message := range mirror.messages[session] {
		got = append(got, message.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("transcript = %q, want %q", got, want)
	}
}

func TestNativeHistoryShrinksPageAtSameCursor(t *testing.T) {
	const cursor = "opaque-history-position"
	requests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		query := req.URL.Query()
		if query.Get("cursor") != cursor {
			t.Errorf("second-page cursor changed: %q", query.Get("cursor"))
		}
		limit := query.Get("limit")
		requests <- limit
		w.Header().Set("Content-Type", "application/json")
		if limit != "5" {
			w.Header().Set("Content-Length", "67108865")
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"type":"user","id":"msg_older","text":"older message","time":{"created":1}}],"cursor":{"next":"next-position"}}`))
	}))
	defer server.Close()
	client, err := openv2.New(server.URL, openv2.Options{})
	if err != nil {
		t.Fatal(err)
	}
	messages, next, err := readNativeHistory(t.Context(), client, "ses_test", cursor)
	if err != nil || next != "next-position" || len(messages) != 1 || messages[0].Info.ID != "msg_older" {
		t.Fatalf("history = %+v, next=%q, err=%v", messages, next, err)
	}
	close(requests)
	var limits []string
	for limit := range requests {
		limits = append(limits, limit)
	}
	if !slices.Equal(limits, []string{"20", "10", "5"}) {
		t.Fatalf("retried limits = %v", limits)
	}
}

// Run with conformance/rewrite/capture_tui_bootstrap.py --check-tui-sdk to use
// the selected daemon and seeded workspace as wire capture.
func TestNativeStartupAgainstReleasedServer(t *testing.T) {
	endpoint := os.Getenv("OPCODE42_TUI_FIXTURE_URL")
	if endpoint == "" {
		t.Skip("fixture server is launched by capture_tui_bootstrap.py --check-tui-sdk")
	}
	directory := os.Getenv("OPCODE42_TUI_FIXTURE_DIRECTORY")
	password := os.Getenv("OPCODE42_TUI_FIXTURE_PASSWORD")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	client, err := openv2.New(endpoint, openv2.Options{Password: password})
	if err != nil {
		t.Fatal(err)
	}
	unauthorized, err := openv2.New(endpoint, openv2.Options{Password: password + "-invalid"})
	if err != nil {
		t.Fatal(err)
	}
	var auth *openv2.HTTPError
	if _, err := readNativeStartup(ctx, unauthorized, Config{Directory: directory}); !errors.As(err, &auth) || auth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid credentials admitted: %v", err)
	}

	for _, prompt := range []string{"", "Start an unrelated conversation"} {
		startup, err := readNativeStartup(ctx, client, Config{Directory: directory, Prompt: prompt})
		if err != nil || startup.selected != nil || len(startup.sessions) < 2 || startup.nextSessions == "" {
			t.Fatalf("startup without explicit session (prompt=%q) = %+v, %v", prompt, startup, err)
		}
	}
	const source = "ses_tui_source"
	selected, err := readNativeStartup(ctx, client, Config{Directory: directory, SessionID: source})
	if err != nil || selected.server.Version == "" || selected.location.Directory != directory ||
		selected.selected == nil || selected.selected.ID != source || selected.selected.Directory != directory {
		t.Fatalf("explicit startup = %+v, %v", selected, err)
	}
	continued, err := readNativeStartup(ctx, client, Config{Directory: directory, Continue: true})
	if err != nil || continued.selected == nil || len(continued.sessions) < 2 ||
		continued.selected.ID != continued.sessions[0].ID || continued.selected.ID == source || continued.selected.ParentID != "" {
		t.Fatalf("continue = %+v, %v", continued, err)
	}
	for _, session := range continued.sessions {
		if session.ID == "ses_tui_archived" || session.ID == "ses_tui_child" {
			t.Fatalf("excluded session in root picker: %+v", session)
		}
	}
	transcript, cursor, err := readNativeHistory(ctx, client, source, "")
	if err != nil || len(transcript) != 4 || cursor == "" {
		t.Fatalf("history page has %d items, cursor=%q, err=%v", len(transcript), cursor, err)
	}
	if last, end, err := readNativeHistory(ctx, client, source, cursor); err != nil || len(last) != 0 || end != "" {
		t.Fatalf("after oldest history = %+v, cursor=%q, err=%v", last, end, err)
	}
	m := New(Config{NoAnim: true, Theme: "opcode42-dark"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 100, Height: 40})
	m.store = m.store.replaceHistory(source, transcript)
	for _, message := range m.store.messages[source] {
		content := ansi.Strip(m.renderMessage(message, m.store.parts[message.ID]))
		if !strings.Contains(content, "First fixture") && !strings.Contains(content, "Second fixture") {
			t.Fatalf("native message %s did not render its transcript text: %q", message.ID, content)
		}
	}
	newest := transcript[0]
	if newest.Info.ModelID != "tui-bootstrap" || newest.Info.Tokens.Output != 4 ||
		newest.Parts[0].Type != "reasoning" || !newest.Parts[0].Time.Done() {
		t.Fatalf("native assistant metadata = %+v", newest)
	}
	forked, err := readNativeStartup(ctx, client, Config{Directory: directory, SessionID: source, Fork: true})
	if err != nil || forked.selected == nil || forked.selected.ID == source {
		t.Fatalf("fork = %+v, %v", forked, err)
	}
	branch, _, err := readNativeHistory(ctx, client, forked.selected.ID, "")
	if err != nil || len(branch) != len(transcript) || branch[0].Info.ID == transcript[0].Info.ID ||
		branch[0].Parts[len(branch[0].Parts)-1].Text != "Second fixture reply" {
		t.Fatalf("fork transcript = %+v, %v", branch, err)
	}
	continuedFork, err := readNativeStartup(ctx, client, Config{Directory: directory, Continue: true, Fork: true})
	if err != nil || continuedFork.selected == nil || len(continuedFork.sessions) == 0 ||
		continuedFork.selected.ID == continuedFork.sessions[0].ID {
		t.Fatalf("continue and fork = %+v, %v", continuedFork, err)
	}
	durableFork, err := client.Session(ctx, continuedFork.selected.ID)
	if err != nil || durableFork.Fork == nil || durableFork.Fork.SessionID != continuedFork.sessions[0].ID {
		t.Fatalf("continue and fork origin = %+v, %v", durableFork.Fork, err)
	}
	t.Logf("Verified native %s credentials, workspace resolve, explicit attach, continue, rendered history and durable fork", selected.server.Version)
	verifyNativePromptAdmission(ctx, t, client, directory)
}

func verifyNativePromptAdmission(ctx context.Context, t *testing.T, client *openv2.Client, directory string) {
	t.Helper()
	const sessionID, promptID = "ses_tui_sdk_admission", "msg_tui_sdk_admission"
	input := openv2.SessionCreate{ID: sessionID, Title: "SDK admission fixture", Location: &openv2.LocationReference{Directory: directory}}
	for range 2 {
		session, err := client.CreateSession(ctx, input)
		if err != nil || session.ID != sessionID || session.Location.Directory != directory {
			t.Fatalf("create = %+v, %v", session, err)
		}
	}
	if err := client.SelectAgent(ctx, sessionID, "plan"); err != nil {
		t.Fatal(err)
	}
	resumed := false
	prompt := openv2.Prompt{ID: promptID, Text: "Native SDK inbox check", Delivery: openv2.Queue, Resume: &resumed}
	for range 2 {
		item, err := client.AdmitPrompt(ctx, sessionID, prompt)
		if err != nil || item.ID != promptID || item.SessionID != sessionID || item.Delivery != openv2.Queue {
			t.Fatalf("admission = %+v, %v", item, err)
		}
	}
	if items, err := client.Inbox(ctx, sessionID); err != nil || len(items) != 1 || items[0].ID != promptID {
		t.Fatalf("inbox after retry = %+v, %v", items, err)
	}
	if active, err := client.ActiveSessions(ctx); err != nil || active[sessionID].Type != "" {
		t.Fatalf("the paused prompt should remain in the inbox: %+v, %v", active, err)
	}
	if err := client.CancelPrompt(ctx, sessionID, promptID); err != nil {
		t.Fatal(err)
	}
	if items, err := client.Inbox(ctx, sessionID); err != nil || len(items) != 0 {
		t.Fatalf("inbox after cancel = %+v, %v", items, err)
	}
	title, archived := "Renamed SDK fixture", true
	if err := client.UpdateSession(ctx, sessionID, openv2.SessionUpdate{Title: &title, Archived: &archived}); err != nil {
		t.Fatal(err)
	}
	stored, err := client.Session(ctx, sessionID)
	if err != nil || stored.Title != title || stored.Time.Archived == nil || stored.Agent != "plan" {
		t.Fatalf("stored mutation = %+v, %v", stored, err)
	}
	if err := client.DeleteSession(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	var missing *openv2.HTTPError
	if _, err := client.Session(ctx, sessionID); !errors.As(err, &missing) || missing.StatusCode != http.StatusNotFound {
		t.Fatalf("session after delete = %v", err)
	}
	t.Log("Verified idempotent session and prompt creation, paused inbox cancel, agent selection, archive and deletion with model execution paused")
}

func TestNativePromptStreamingAgainstReleasedServer(t *testing.T) {
	endpoint := os.Getenv("OPCODE42_TUI_FIXTURE_URL")
	if endpoint == "" {
		t.Skip("scripted release server is launched by capture_tui_bootstrap.py --check-tui-sdk")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	client, err := openv2.New(endpoint, openv2.Options{Password: os.Getenv("OPCODE42_TUI_FIXTURE_PASSWORD")})
	if err != nil {
		t.Fatal(err)
	}
	directory := os.Getenv("OPCODE42_TUI_FIXTURE_DIRECTORY")
	for {
		models, err := client.Models(ctx, directory)
		if err == nil && slices.ContainsFunc(models, func(model openv2.CatalogModel) bool {
			return model.ProviderID == "fixture" && model.ID == "scripted" && model.Enabled
		}) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("configured native model was absent: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	if model, err := client.DefaultModel(ctx, directory); err != nil || model == nil || model.ID != "scripted" {
		t.Fatalf("workspace default = %+v, %v", model, err)
	}
	if agents, err := client.Agents(ctx, directory); err != nil || !slices.ContainsFunc(agents, func(agent openv2.CatalogAgent) bool {
		return agent.ID == "build" && !agent.Hidden
	}) {
		t.Fatalf("workspace agent was absent: %v", err)
	}
	const fileName = "native fixture λ.txt"
	if err := os.WriteFile(filepath.Join(directory, fileName), []byte("V2 file readback"), 0o600); err != nil {
		t.Fatal(err)
	}
	if files, err := client.FindFiles(ctx, directory, "native fixture", 5); err != nil || len(files) != 1 || files[0].Path != fileName {
		t.Fatalf("native file matches = %+v, %v", files, err)
	}
	if content, truncated, err := client.ReadFile(ctx, directory, fileName, 10); err != nil || !truncated || string(content) != "V2 file re" {
		t.Fatalf("file preview = %q, truncated=%v, err=%v", content, truncated, err)
	}
	const sessionID, promptID = "ses_tui_sdk_stream", "msg_zz_tui_sdk_stream"
	created, err := client.CreateSession(ctx, openv2.SessionCreate{ID: sessionID, Title: "SDK streaming fixture"})
	if err != nil || created.ID != sessionID {
		t.Fatalf("session = %+v, %v", created, err)
	}
	if err := client.SelectModel(ctx, sessionID, openv2.Model{ProviderID: "fixture", ID: "scripted"}); err != nil {
		t.Fatal(err)
	}
	stream, err := client.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if first, err := stream.Recv(); err != nil || first.Type != "server.connected" {
		t.Fatalf("stream handshake = %+v, %v", first, err)
	}
	resumed := false
	input := openv2.Prompt{ID: promptID, Text: "Scripted Go SDK workload", Delivery: openv2.Queue, Resume: &resumed}
	if _, err := client.AdmitPrompt(ctx, sessionID, input); err != nil {
		t.Fatal(err)
	}
	// Steering a paused item starts execution on the released server.
	if err := client.SetDelivery(ctx, sessionID, promptID, openv2.Steer); err != nil {
		t.Fatal(err)
	}
	var received strings.Builder
	liveTranscript := newStore()
	for {
		event, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		liveTranscript = liveTranscript.reduceNativeTranscript(sessionID, event)
		var data struct {
			Session string `json:"sessionID"`
			Delta   string `json:"delta"`
		}
		if json.Unmarshal(event.Data, &data) != nil || data.Session != sessionID {
			continue
		}
		if event.Type == "session.text.delta" {
			received.WriteString(data.Delta)
		}
		if event.Type == "session.execution.failed" {
			t.Fatalf("scripted turn failed: %s", event.Data)
		}
		if event.Type == "session.execution.succeeded" {
			break
		}
	}
	const reply = "scripted turn complete"
	if received.String() != reply {
		t.Fatalf("streamed reply = %q", received.String())
	}
	items, _, err := readNativeHistory(ctx, client, sessionID, "")
	if err != nil || len(items) != 2 || items[1].Info.ID != promptID || items[1].Parts[0].Text != input.Text ||
		items[0].Parts[len(items[0].Parts)-1].Text != reply {
		t.Fatalf("durable scripted transcript = %+v, %v", items, err)
	}
	storedAssistant := items[0]
	if storedAssistant.Info.ID >= promptID {
		t.Fatalf("fixture user ID %q should sort after assistant ID %q", promptID, storedAssistant.Info.ID)
	}
	stored := newStore().ingestNativePage(sessionID, items, false)
	if messages := stored.messages[sessionID]; messages[0].ID != promptID || messages[1].ID != storedAssistant.Info.ID {
		t.Fatalf("user and assistant display order = %+v", messages)
	}
	liveParts := liveTranscript.parts[storedAssistant.Info.ID]
	if len(liveTranscript.messages[sessionID]) != 1 || len(liveParts) != len(storedAssistant.Parts) {
		t.Fatalf("streamed assistant = %+v, %+v", liveTranscript.messages[sessionID], liveParts)
	}
	for index, durable := range storedAssistant.Parts {
		live := liveParts[index]
		if live.ID != durable.ID || live.Text != durable.Text || !live.Time.Done() {
			t.Fatalf("streamed part %+v differs from durable part %+v", live, durable)
		}
	}
	t.Log("Verified native model selection, steer-triggered execution, real SSE deltas and matching durable history using the loopback model")
}
