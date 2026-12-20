package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

func TestResponsesSocketReusesHistoryAndRestartsRejectedContinuation(t *testing.T) {
	type request struct {
		responsesCreate
		connection int32
		token      string
	}
	observed := make(chan request, 10)
	var connections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Header.Get("OpenAI-Beta") != responsesSocketVersion {
			t.Error("missing Responses handshake details")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		connection := connections.Add(1)
		for i := 1; ; i++ {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var create responsesCreate
			if err := json.Unmarshal(raw, &create); err != nil {
				t.Errorf("decode response.create: %v", err)
				return
			}
			observed <- request{create, connection, r.Header.Get("Authorization")}
			if connection == 1 && i == 3 {
				reject := `{"type":"error","error":{"code":"previous_response_not_found","message":"stale context"}}`
				if err := conn.Write(r.Context(), websocket.MessageText, []byte(reject)); err != nil {
					return
				}
				continue
			}
			id := fmt.Sprintf("resp_%d_%d", connection, i)
			for _, frame := range socketTestFrames(id) {
				if conn.Write(r.Context(), websocket.MessageText, []byte(frame)) != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	socket := NewResponsesSocket(t.Context())
	t.Cleanup(socket.Close)
	client := NewResponses(Options{BaseURL: server.URL, APIKey: "first-token"}, "openai")
	var history []llm.ModelMessage
	for _, prompt := range []string{"first", "second", "third"} {
		history = append(history, llm.ModelMessage{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: prompt}}})
		socketTestCompletion(t, client, socket, history)
		history = append(history, llm.ModelMessage{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "fixture reply"}}})
	}
	history[0].Content[0].Text = "edited history"
	history = append(history, llm.ModelMessage{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "after edit"}}})
	socketTestCompletion(t, client, socket, history)
	rotated := NewResponses(Options{BaseURL: server.URL, APIKey: "rotated-token"}, "openai")
	socketTestCompletion(t, rotated, socket, history)

	for _, want := range []struct {
		connection int32
		previous   string
		items      int
		token      string
	}{
		{1, "", 1, "first-token"}, {1, "resp_1_1", 1, "first-token"}, {1, "resp_1_2", 1, "first-token"},
		{2, "", 5, "first-token"}, {2, "", 7, "first-token"}, {3, "", 7, "rotated-token"},
	} {
		select {
		case got := <-observed:
			if got.Type != "response.create" || got.Stream || got.CacheKey != "fixture-affinity" ||
				got.connection != want.connection || got.PreviousResponseID != want.previous || len(got.Input) != want.items ||
				got.token != "Bearer "+want.token {
				t.Fatalf("unexpected request on connection %d with predecessor %q and %d items", got.connection, got.PreviousResponseID, len(got.Input))
			}
		default:
			t.Fatal("missing expected Responses WebSocket request")
		}
	}
	if len(observed) != 0 {
		t.Fatal("unexpected extra Responses WebSocket request")
	}
}

func TestResponsesSocketFallsBackToHTTPAfterRefusedUpgrade(t *testing.T) {
	var upgrades, posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			upgrades.Add(1)
			http.Error(w, "fixture refused upgrade", http.StatusUpgradeRequired)
			return
		}
		posts.Add(1)
		var request responsesRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Stream {
			t.Error("fallback did not send a streaming HTTP request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range socketTestFrames("resp_http") {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
		}
	}))
	t.Cleanup(server.Close)
	socket := NewResponsesSocket(t.Context())
	t.Cleanup(socket.Close)
	client := NewResponses(Options{BaseURL: server.URL}, "openai")
	socketTestCompletion(t, client, socket, nil)
	socketTestCompletion(t, client, socket, nil)
	if upgrades.Load() != 1 || posts.Load() != 2 {
		t.Fatalf("unexpected fallback traffic: %d upgrade attempts, %d HTTP requests", upgrades.Load(), posts.Load())
	}
}

func socketTestFrames(id string) []string {
	return []string{
		fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id),
		fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[{"type":"message","id":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"fixture reply","annotations":[]}]}]}}`, id),
	}
}

func socketTestCompletion(t *testing.T, client *ResponsesClient, socket *ResponsesSocket, messages []llm.ModelMessage) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	events, err := client.StreamSocket(ctx, &llm.Request{Model: "fixture", Messages: messages}, socket, "fixture-affinity")
	if err != nil {
		t.Fatal(err)
	}
	var text string
	var completed bool
	for event := range events {
		switch event.Type {
		case llm.EventTextDelta:
			text += event.Text
		case llm.EventFinish:
			completed = true
		case llm.EventProviderError:
			t.Fatal(event.Message)
		}
	}
	if !completed || text != "fixture reply" {
		t.Fatalf("incomplete stream, text %q", text)
	}
}
