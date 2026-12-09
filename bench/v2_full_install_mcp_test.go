//go:build bench && (darwin || linux)

package bench

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/rotemmiz/opcode42/bench/scripted"
)

const (
	fullInstallProvider = "full-install"
	fullInstallModel    = "probe"
	fullInstallMCPTool  = "fixture_echo"
	fullInstallCallID   = "call_full_install_echo"
	fullInstallInput    = "warm-location"
	fullInstallPrompt   = "Call the configured fixture echo tool once."
	fullInstallReply    = "Fixture echo verified."
)

func fullInstallEchoModel(marker string) (*scripted.Model, error) {
	arguments, err := json.Marshal(map[string]string{"text": fullInstallInput})
	if err != nil {
		return nil, err
	}
	call := scripted.Script{
		Model: fullInstallModel, FinishReason: "tool_calls", InputTokens: 100, OutputTokens: 20,
		Chunks: []scripted.Chunk{{Delta: map[string]any{
			"tool_calls": []any{map[string]any{
				"index": 0, "id": fullInstallCallID, "type": "function",
				"function": map[string]string{"name": fullInstallMCPTool, "arguments": string(arguments)},
			}},
		}}},
	}
	reply := scripted.Script{
		Model: fullInstallModel, FinishReason: "stop", InputTokens: 130, OutputTokens: 8,
		Chunks: []scripted.Chunk{{Delta: map[string]any{"content": fullInstallReply}}},
	}
	return scripted.NewToolRoundTrip(call, reply, fullInstallCallID, marker+":"+fullInstallInput)
}

type fullInstallMCPEvent struct {
	Method string `json:"method"`
	PID    int    `json:"pid"`
	Parent int    `json:"ppid"`
	CWD    string `json:"cwd"`
	Name   string `json:"name"`
	Args   struct {
		Text string `json:"text"`
	} `json:"arguments"`
}

type fullInstallTurnTrace struct {
	Provider []scripted.Request       `json:"provider"`
	History  []scriptedHistoryMessage `json:"history"`
}

func fullInstallMCPLoad(ctx context.Context, client pilotClient, scope, directory string) error {
	type server struct {
		Name   string `json:"name"`
		Status struct {
			State string `json:"status"`
		} `json:"status"`
	}
	for {
		var available struct {
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
			Data []server `json:"data"`
		}
		if _, err := client.call(ctx, http.MethodGet, "/api/mcp?"+scope, nil, &available, http.StatusOK); err != nil {
			return err
		}
		if available.Location.Directory != directory || len(available.Data) != 1 || available.Data[0].Name != "fixture" {
			return fmt.Errorf("unexpected MCP scope or fixture: %+v", available)
		}
		switch state := available.Data[0].Status.State; state {
		case "connected":
			return nil
		case "pending":
			if err := pilotSleepUntil(ctx, time.Now().Add(100*time.Millisecond)); err != nil {
				return fmt.Errorf("fixture MCP did not connect: %w", err)
			}
		default:
			return fmt.Errorf("fixture MCP returned state %q", state)
		}
	}
}

func verifyFullInstallEcho(ctx context.Context, client pilotClient, loc *fullInstallLocation) (fullInstallMCPEvent, error) {
	user, history, err := fetchScriptedTurn(ctx, client, loc.SessionID, fullInstallPrompt)
	if err != nil {
		return fullInstallMCPEvent{}, err
	}
	calls := loc.model.Requests()
	loc.turn = &fullInstallTurnTrace{Provider: calls, History: history}
	result := loc.Label + ":" + fullInstallInput
	if err := checkFullInstallHistory(history, user, result); err != nil {
		return fullInstallMCPEvent{}, err
	}
	if err := checkFullInstallProvider(calls, result); err != nil {
		return fullInstallMCPEvent{}, err
	}
	return verifyFullInstallMCPEvents(loc.events, loc.dir)
}

func checkFullInstallHistory(history []scriptedHistoryMessage, user scriptedAdmission, result string) error {
	var users, replies, tools, idle int
	for _, message := range history {
		if len(message.Error) != 0 && string(message.Error) != "null" {
			return fmt.Errorf("persisted %s error: %s", message.Type, message.Error)
		}
		switch message.Type {
		case "user":
			if message.ID != user.ID || message.Text != fullInstallPrompt {
				return fmt.Errorf("unexpected persisted user message: %+v", message)
			}
			users++
		case "idle":
			if message.Outcome != "succeeded" {
				return fmt.Errorf("unexpected persisted outcome %q", message.Outcome)
			}
			idle++
		case "assistant":
			if message.Time.Completed <= 0 || len(message.Content) != 1 {
				return fmt.Errorf("unexpected persisted assistant message: %+v", message)
			}
			part := message.Content[0]
			switch part.Type {
			case "tool":
				tools++
				if part.ID != fullInstallCallID || part.Name != fullInstallMCPTool ||
					part.State.Status != "completed" || part.State.Input.Text != fullInstallInput ||
					len(part.State.Content) != 1 || part.State.Content[0].Type != "text" || part.State.Content[0].Text != result {
					return fmt.Errorf("unexpected persisted MCP call: %+v", part)
				}
			case "text":
				if part.Text != fullInstallReply || message.Finish != "stop" {
					return fmt.Errorf("unexpected persisted assistant reply: %+v", message)
				}
				replies++
			default:
				return fmt.Errorf("unexpected persisted content type %q", part.Type)
			}
		default:
			return fmt.Errorf("unexpected persisted message type %q", message.Type)
		}
	}
	if users != 1 || replies != 1 || tools != 1 || idle != 1 {
		return fmt.Errorf("incomplete MCP round trip in history: users=%d replies=%d tools=%d idle=%d", users, replies, tools, idle)
	}
	return nil
}

func checkFullInstallProvider(calls []scripted.Request, result string) error {
	if len(calls) != 2 {
		return fmt.Errorf("expected two scripted provider requests, got %d", len(calls))
	}
	offered := false
	for _, tool := range calls[0].Tools {
		if tool.Function.Name != fullInstallMCPTool {
			continue
		}
		var schema struct {
			Properties map[string]struct {
				Type string `json:"type"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(tool.Function.Parameters, &schema); err != nil ||
			schema.Properties["text"].Type != "string" || !slices.Contains(schema.Required, "text") {
			return fmt.Errorf("MCP tool does not require a string text parameter: %s", tool.Function.Parameters)
		}
		offered = true
	}
	var toolResults, toolCalls int
	for _, message := range calls[1].Messages {
		for _, call := range message.ToolCalls {
			var args map[string]string
			if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil || len(args) != 1 ||
				args["text"] != fullInstallInput || call.ID != fullInstallCallID || call.Function.Name != fullInstallMCPTool {
				return fmt.Errorf("unexpected MCP tool call in continuation: %+v", call)
			}
			toolCalls++
		}
		if message.Role == "tool" {
			var value string
			if message.ToolCallID != fullInstallCallID || json.Unmarshal(message.Content, &value) != nil || value != result {
				return fmt.Errorf("unexpected MCP tool result in continuation: %s", message.Content)
			}
			toolResults++
		}
	}
	if !offered || toolResults != 1 || toolCalls != 1 {
		return fmt.Errorf("MCP tool or expected tool continuation missing at scripted provider")
	}
	return nil
}

func verifyFullInstallMCPEvents(file, directory string) (fullInstallMCPEvent, error) {
	input, err := os.Open(file)
	if err != nil {
		return fullInstallMCPEvent{}, err
	}
	defer func() { _ = input.Close() }()
	scanner := bufio.NewScanner(input)
	var process fullInstallMCPEvent
	var initialized, calls int
	for scanner.Scan() {
		var event fullInstallMCPEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return process, err
		}
		if event.CWD != directory || event.PID <= 0 || event.Parent <= 0 ||
			(process.PID != 0 && (event.PID != process.PID || event.Parent != process.Parent)) {
			return process, fmt.Errorf("unexpected MCP fixture process or location: %+v", event)
		}
		process = event
		switch event.Method {
		case "initialize":
			initialized++
		case "tools/call":
			if event.Name != "echo" || event.Args.Text != fullInstallInput {
				return process, fmt.Errorf("unexpected MCP fixture input: %+v", event)
			}
			calls++
		default:
			return process, fmt.Errorf("unexpected MCP fixture event: %s", event.Method)
		}
	}
	if err := scanner.Err(); err != nil {
		return process, err
	}
	if initialized != 1 || calls != 1 {
		return process, fmt.Errorf("unexpected MCP event count: initialized=%d calls=%d", initialized, calls)
	}
	return process, nil
}
