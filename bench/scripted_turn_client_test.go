//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
)

func createScriptedSession(ctx context.Context, client pilotClient, w scriptedTurnWorkload) (string, error) {
	body := map[string]any{
		"title":    w.SessionTitle,
		"location": map[string]string{"directory": client.dir},
		"model":    map[string]string{"providerID": w.ProviderID, "id": w.Script.Model},
	}
	var session pilotEnvelope[pilotSession]
	if _, err := client.call(ctx, http.MethodPost, "/api/session", body, &session, http.StatusOK); err != nil {
		return "", err
	}
	if session.Data.ID == "" || session.Data.Title != w.SessionTitle {
		return "", fmt.Errorf("scripted session create returned ID %q and title %q, want a session with title %q",
			session.Data.ID, session.Data.Title, w.SessionTitle)
	}
	return session.Data.ID, nil
}

type scriptedAdmission struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionID"`
	Type      string `json:"type"`
	Payload   struct {
		Text string `json:"text"`
	} `json:"payload"`
}

type scriptedHistoryMessage struct {
	ID      string                `json:"id"`
	Type    string                `json:"type"`
	Text    string                `json:"text"`
	Content []scriptedHistoryPart `json:"content"`
	Finish  string                `json:"finish"`
	Tokens  scriptedHistoryTokens `json:"tokens"`
	Outcome string                `json:"outcome"`
	Error   json.RawMessage       `json:"error"`
	Time    struct {
		Completed float64 `json:"completed"`
	} `json:"time"`
}

type scriptedHistoryTokens struct {
	Input  int `json:"input"`
	Output int `json:"output"`
}

type scriptedHistoryPart struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	State struct {
		Status string `json:"status"`
		Input  struct {
			Path string `json:"path"`
			Text string `json:"text"`
		} `json:"input"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"state"`
}

func completeScriptedTurn(ctx context.Context, client pilotClient, id, text string, w scriptedTurnWorkload) error {
	user, messages, err := fetchScriptedTurn(ctx, client, id, text)
	if err != nil {
		return err
	}
	if err := verifyScriptedHistory(messages, user.ID, text, client.dir, w); err != nil {
		return fmt.Errorf("session %q history: %w", id, err)
	}
	return nil
}

func fetchScriptedTurn(ctx context.Context, client pilotClient, id, text string) (scriptedAdmission, []scriptedHistoryMessage, error) {
	sessionPath := "/api/session/" + url.PathEscape(id)
	var admitted pilotEnvelope[scriptedAdmission]
	if _, err := client.call(ctx, http.MethodPost, sessionPath+"/prompt", map[string]string{"text": text}, &admitted, http.StatusOK); err != nil {
		return scriptedAdmission{}, nil, err
	}
	user := admitted.Data
	if user.ID == "" || user.SessionID != id || user.Type != "user" || user.Payload.Text != text {
		return user, nil, fmt.Errorf("session %q did not admit the scripted user message: %+v", id, user)
	}
	waitPath := "/api/experimental/session/" + url.PathEscape(id) + "/wait"
	if _, err := client.call(ctx, http.MethodPost, waitPath, nil, nil, http.StatusNoContent); err != nil {
		return user, nil, err
	}
	var history pilotEnvelope[[]scriptedHistoryMessage]
	if _, err := client.call(ctx, http.MethodGet, sessionPath+"/message", nil, &history, http.StatusOK); err != nil {
		return user, nil, err
	}
	return user, history.Data, nil
}

func verifyScriptedHistory(messages []scriptedHistoryMessage, userID, prompt, workspace string, w scriptedTurnWorkload) error {
	var users, assistants, reads, idle int
	for _, msg := range messages {
		if len(msg.Error) != 0 && string(msg.Error) != "null" {
			return fmt.Errorf("persisted %s error: %s", msg.Type, msg.Error)
		}
		switch msg.Type {
		case "user":
			users++
			if msg.ID != userID || msg.Text != prompt {
				return fmt.Errorf("persisted user message %q with text %q does not match admitted message %q with text %q",
					msg.ID, msg.Text, userID, prompt)
			}
		case "assistant":
			var reply strings.Builder
			var messageReads int
			for _, part := range msg.Content {
				switch part.Type {
				case "text":
					reply.WriteString(part.Text)
				case "tool":
					if err := verifyScriptedRead(part, workspace, w); err != nil {
						return err
					}
					messageReads++
				default:
					return fmt.Errorf("unexpected persisted assistant content type %q", part.Type)
				}
			}
			reads += messageReads
			if messageReads > 0 && reply.Len() == 0 {
				continue
			}
			assistants++
			wantTokens := scriptedHistoryTokens{Input: w.Script.InputTokens, Output: w.Script.OutputTokens}
			tokensMatch := w.ReadFixture != nil || msg.Tokens == wantTokens
			if reply.String() != w.ExpectedReply || msg.Finish != w.Script.FinishReason || msg.Time.Completed <= 0 || !tokensMatch {
				return fmt.Errorf("unexpected persisted assistant result: text=%q, finish=%q, completed=%t, tokens=%+v",
					reply.String(), msg.Finish, msg.Time.Completed > 0, msg.Tokens)
			}
		case "idle":
			idle++
			if msg.Outcome != "succeeded" {
				return fmt.Errorf("unexpected persisted outcome %q", msg.Outcome)
			}
		default:
			return fmt.Errorf("unexpected persisted message type %q", msg.Type)
		}
	}
	wantReads := 0
	if w.ReadFixture != nil {
		wantReads = 1
	}
	if users != 1 || assistants != 1 || reads != wantReads || idle != 1 {
		return fmt.Errorf("unexpected message counts: %d users, %d final assistants, %d reads (want %d), %d idle",
			users, assistants, reads, wantReads, idle)
	}
	return nil
}

func verifyScriptedRead(part scriptedHistoryPart, workspace string, w scriptedTurnWorkload) error {
	fixture := w.ReadFixture
	if fixture == nil || part.ID != scriptedReadCallID || part.Name != "read" || part.State.Status != "completed" {
		return fmt.Errorf("unexpected persisted tool part %q: name=%q, status=%q", part.ID, part.Name, part.State.Status)
	}
	wantPath := filepath.Join(workspace, fixture.File)
	if part.State.Input.Path != wantPath {
		return fmt.Errorf("persisted read path %q does not address fixture %q", part.State.Input.Path, wantPath)
	}
	for _, output := range part.State.Content {
		if output.Type == "text" && strings.Contains(output.Text, fixture.Value) {
			return nil
		}
	}
	return fmt.Errorf("persisted read result lacks the contents of fixture %q", fixture.File)
}
