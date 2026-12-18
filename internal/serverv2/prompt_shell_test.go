package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

const fixtureShellCommand = "printf '%s\\n' \"$FIXTURE_OUTPUT\"; printf 'side effect' > result.txt"

type permissionShellProvider struct{ permitted bool }

func (provider permissionShellProvider) Resolve(_ context.Context, _, _, _, model, _ string) (v2provider.Selection, error) {
	if model == "" {
		model = "shell"
	}
	return v2provider.Selection{
		Agent: "build", ProviderID: "fixture", ModelID: model, WireModelID: model, Provider: provider,
	}, nil
}

func (permissionShellProvider) Capability() llm.Capability {
	return llm.Capability{Streaming: true, ToolCalls: true}
}

func (provider permissionShellProvider) Stream(_ context.Context, request *llm.Request) (<-chan llm.Event, error) {
	const call = "call_fixture_shell"
	events := make(chan llm.Event, 5)
	defer close(events)
	last := request.Messages[len(request.Messages)-1]
	switch last.Role {
	case llm.RoleUser:
		if !slices.ContainsFunc(request.Tools, func(tool llm.ToolDefinition) bool { return tool.Name == "shell" }) {
			return nil, errors.New("model was not offered the shell tool")
		}
		args := map[string]any{"command": fixtureShellCommand}
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		for _, event := range []llm.Event{
			{Type: llm.EventToolInputStart, ID: call, Name: "shell"},
			{Type: llm.EventToolInputDelta, ID: call, Delta: string(raw)},
			{Type: llm.EventToolInputEnd, ID: call},
			{Type: llm.EventToolCall, ID: call, Name: "shell", Input: args},
			{Type: llm.EventStepFinish, Reason: "tool-calls", RawReason: "tool_calls"},
		} {
			events <- event
		}
	case llm.RoleTool:
		if request.Model != "after-approval" {
			return nil, errors.New("tool continuation did not use the switched model")
		}
		result := last.Content[0]
		if result.ToolCallID != call || result.IsError == provider.permitted {
			return nil, errors.New("model received the wrong shell result")
		}
		want := `{"error":{"type":"tool.execution","message":"Do not run this command"},"content":[]}`
		if provider.permitted {
			want = "shell output\n"
		} else if result.TranscriptOutput == nil || *result.TranscriptOutput != "Do not run this command" {
			return nil, errors.New("transcript did not retain the shell rejection message")
		}
		if result.Output != want {
			return nil, errors.New("model received the wrong output")
		}
		events <- llm.Event{Type: llm.EventTextDelta, Text: "model saw the tool result"}
		events <- llm.Event{Type: llm.EventStepFinish, Reason: "stop", RawReason: "stop"}
	default:
		return nil, errors.New("unexpected shell model history")
	}
	return events, nil
}

func TestPromptShellWaitsForOwningPermission(t *testing.T) {
	for _, permitted := range []bool{true, false} {
		decision := "reject"
		if permitted {
			decision = "once"
		}
		t.Run(decision, func(t *testing.T) {
			dir := permissionTestDirectory(t)
			t.Setenv("SHELL", "/bin/sh")
			db, err := storage.Open(filepath.Join(dir, "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			ctx, stop := context.WithCancel(context.Background())
			t.Cleanup(stop)
			server, err := New(Options{
				Version: "test", Cwd: dir, Address: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4096},
				Projects: project.NewCatalog(db), Sessions: session.NewStore(db), Runs: runstate.New(),
				Transcript: transcript.NewStore(db), PromptContext: ctx,
				PromptResolver: permissionShellProvider{permitted}, ShellStateDir: filepath.Join(dir, "shell"),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				stop()
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := server.Close(cleanup); err != nil {
					t.Error(err)
				}
			})
			const route = "/api/session/ses_tool"
			callPromptAPI(t, server, "POST", "/api/session", `{"id":"ses_tool","title":"shell","permissions":[
				{"action":"shell","resource":"*","effect":"ask"}]}`, http.StatusOK)
			callPromptAPI(t, server, "PUT", route+"/environment", `{"variables":{"FIXTURE_OUTPUT":"shell output"}}`, http.StatusNoContent)
			callPromptAPI(t, server, "POST", route+"/prompt", `{"text":"Run the fixture"}`, http.StatusOK)
			request := waitForShellPermission(t, server, route)
			resultPath := filepath.Join(dir, "result.txt")
			if _, err := os.Stat(resultPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("shell ran before permission: %v", err)
			}
			if request.Source == nil || request.Source.Type != "tool" || request.Source.ID != "call_fixture_shell" {
				t.Fatalf("unexpected permission source: %+v", request.Source)
			}
			callPromptAPI(t, server, "POST", route+"/model", `{"model":{"providerID":"fixture","id":"after-approval"}}`, http.StatusNoContent)
			reply, err := json.Marshal(map[string]string{"decision": decision, "message": "Do not run this command"})
			if err != nil {
				t.Fatal(err)
			}
			callPromptAPI(t, server, "POST", route+"/permission/"+request.ID+"/reply", string(reply), http.StatusNoContent)
			waitPromptIdle(t, server)
			result, err := os.ReadFile(resultPath)
			if permitted && (err != nil || string(result) != "side effect") {
				t.Fatalf("permitted shell result %q: %v", result, err)
			}
			if !permitted && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("denied shell created a result: %q, %v", result, err)
			}
			history := callPromptAPI(t, server, "GET", route+"/message?order=asc", "", http.StatusOK)
			if !strings.Contains(history, `"rawFinish":"tool_calls"`) ||
				!strings.Contains(history, `"text":"model saw the tool result"`) ||
				!strings.Contains(history, `"outcome":"succeeded"`) {
				t.Fatalf("shell continuation did not finish: %s", history)
			}
		})
	}
}

func waitForShellPermission(t *testing.T, server *Server, route string) permissionRequest {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		body := callPromptAPI(t, server, "GET", route+"/permission", "", http.StatusOK)
		var result dataResponse[[]permissionRequest]
		if err := json.Unmarshal([]byte(body), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Data) == 1 {
			return result.Data[0]
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("model shell did not request permission")
	return permissionRequest{}
}
