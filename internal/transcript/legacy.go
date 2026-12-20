// Package transcript stores and projects V2 session history.
package transcript

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"mime"
	"net/url"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/message"
)

// ProjectLegacy renders a legacy message as a V2 user or assistant message.
// Parts are visited in the order supplied by the store. partTimes supplies
// creation times from the legacy part table, keyed by the part's storage ID.
func ProjectLegacy(legacy message.WithParts, partTimes map[string]int64) (json.RawMessage, error) {
	if (legacy.Info.User == nil) == (legacy.Info.Assistant == nil) {
		return nil, fmt.Errorf("legacy transcript: expected one message role")
	}
	if id := legacy.Info.ID(); !strings.HasPrefix(id, "msg_") {
		return nil, fmt.Errorf("legacy transcript: message ID %q does not start with msg_", id)
	}
	if legacy.Info.User != nil {
		return json.Marshal(projectLegacyUser(legacy.Info.User, legacy.Parts))
	}
	assistant, err := projectLegacyAssistant(legacy.Info.Assistant, legacy.Parts, partTimes)
	if err != nil {
		return nil, fmt.Errorf("legacy transcript message %q: %w", legacy.Info.ID(), err)
	}
	return json.Marshal(assistant)
}

type legacyV2Time struct {
	Created   int64  `json:"created"`
	Ran       *int64 `json:"ran,omitempty"`
	Completed *int64 `json:"completed,omitempty"`
}

type legacyV2User struct {
	ID    string         `json:"id"`
	Type  string         `json:"type"`
	Time  legacyV2Time   `json:"time"`
	Text  string         `json:"text"`
	Files []legacyV2File `json:"files,omitempty"`
}

type legacyV2File struct {
	Data   string            `json:"data"`
	MIME   string            `json:"mime"`
	Source map[string]string `json:"source"`
	Name   string            `json:"name,omitempty"`
}

func projectLegacyUser(user *message.UserMessage, parts []message.Part) legacyV2User {
	result := legacyV2User{ID: user.ID, Type: "user", Time: legacyV2Time{Created: user.Time.Created}}
	var text []string
	for _, part := range parts {
		switch part := part.(type) {
		case *message.TextPart:
			if !part.Synthetic && !part.Ignored && part.Text != "" {
				text = append(text, part.Text)
			}
		case *message.FilePart:
			if file, ok := projectLegacyFile(part); ok {
				result.Files = append(result.Files, file)
			}
		}
	}
	// V2 has one text field. Preserve the boundaries of the visible V1 parts.
	result.Text = strings.Join(text, "\n")
	return result
}

func projectLegacyFile(file *message.FilePart) (legacyV2File, bool) {
	header, payload, ok := strings.Cut(file.URL, ",")
	if !ok || len(header) < len("data:") || !strings.EqualFold(header[:len("data:")], "data:") {
		return legacyV2File{}, false
	}
	header = header[len("data:"):]
	isBase64 := strings.HasSuffix(strings.ToLower(header), ";base64")
	if isBase64 {
		header = header[:len(header)-len(";base64")]
	}
	// A media type may be omitted in a data URI. In that case only its
	// parameters follow the scheme, and the media type defaults to text/plain.
	if header == "" || strings.HasPrefix(header, ";") {
		header = "text/plain" + header
		if header == "text/plain" {
			header += ";charset=US-ASCII"
		}
	}
	declaredType, _, err := mime.ParseMediaType(header)
	if err != nil || !strings.Contains(declaredType, "/") {
		return legacyV2File{}, false
	}
	fileMIME := file.MIME
	if fileMIME == "" {
		fileMIME = header
	} else {
		fileType, _, err := mime.ParseMediaType(fileMIME)
		if err != nil || fileType != declaredType {
			return legacyV2File{}, false
		}
	}
	decoded, err := url.PathUnescape(payload)
	if err != nil {
		return legacyV2File{}, false
	}
	data := []byte(decoded)
	if isBase64 {
		data, err = base64.StdEncoding.Strict().DecodeString(decoded)
		if err != nil {
			data, err = base64.RawStdEncoding.Strict().DecodeString(decoded)
			if err != nil {
				return legacyV2File{}, false
			}
		}
	}
	return legacyV2File{
		Data: base64.StdEncoding.EncodeToString(data), MIME: fileMIME, Name: file.Filename,
		Source: map[string]string{"type": "inline"},
	}, true
}

type legacyV2Model struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Variant    string `json:"variant,omitempty"`
}

type legacyV2Tokens struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	Reasoning float64 `json:"reasoning"`
	Cache     struct {
		Read  float64 `json:"read"`
		Write float64 `json:"write"`
	} `json:"cache"`
}

type legacyV2Assistant struct {
	ID      string         `json:"id"`
	Type    string         `json:"type"`
	Time    legacyV2Time   `json:"time"`
	Agent   string         `json:"agent"`
	Model   legacyV2Model  `json:"model"`
	Content []any          `json:"content"`
	Finish  string         `json:"finish,omitempty"`
	Cost    float64        `json:"cost"`
	Tokens  legacyV2Tokens `json:"tokens"`
	Error   *legacyV2Error `json:"error,omitempty"`
}

type legacyV2Text struct {
	Type string        `json:"type"`
	Text string        `json:"text"`
	Time *legacyV2Time `json:"time,omitempty"`
}

func projectLegacyAssistant(assistant *message.AssistantMessage, parts []message.Part, partTimes map[string]int64) (legacyV2Assistant, error) {
	result := legacyV2Assistant{
		ID: assistant.ID, Type: "assistant", Agent: assistant.Agent,
		Time:    legacyV2Time{Created: assistant.Time.Created, Completed: assistant.Time.Completed},
		Model:   legacyV2Model{ID: assistant.ModelID, ProviderID: assistant.ProviderID, Variant: assistant.Variant},
		Content: make([]any, 0, len(parts)),
		Cost:    assistant.Cost,
		Tokens: legacyV2Tokens{
			Input: assistant.Tokens.Input, Output: assistant.Tokens.Output,
			Reasoning: assistant.Tokens.Reasoning, Cache: assistant.Tokens.Cache,
		},
		Error: projectLegacyError(assistant.Error),
	}
	switch assistant.Finish {
	case "stop", "length", "tool-calls", "content-filter", "error", "unknown":
		result.Finish = assistant.Finish
	}

	for _, part := range parts {
		switch part := part.(type) {
		case *message.TextPart:
			if !part.Synthetic && !part.Ignored {
				result.Content = append(result.Content, legacyV2Text{Type: "text", Text: part.Text})
			}
		case *message.ReasoningPart:
			reasoning := legacyV2Text{Type: "reasoning", Text: part.Text}
			if part.Time.Start != 0 || part.Time.End != nil {
				reasoning.Time = &legacyV2Time{Created: part.Time.Start, Completed: part.Time.End}
			}
			result.Content = append(result.Content, reasoning)
		case *message.ToolPart:
			created, ok := partTimes[part.ID]
			tool, err := projectLegacyTool(part, created, ok)
			if err != nil {
				return legacyV2Assistant{}, fmt.Errorf("tool part %q, call %q: %w", part.ID, part.CallID, err)
			}
			result.Content = append(result.Content, tool)
		}
		// Step, patch, snapshot, retry, file and lifecycle markers are
		// legacy parts. V2 assistant content only admits text, reasoning
		// and tool calls. The legacy markers cannot establish V2 entries,
		// snapshots, or retry state on their own.
	}
	return result, nil
}

type legacyV2Error struct {
	Type       string            `json:"type"`
	Message    string            `json:"message"`
	Status     *int64            `json:"status,omitempty"`
	Response   map[string]string `json:"response,omitempty"`
	RetryAfter *int64            `json:"retryAfterMs,omitempty"`
}

func projectLegacyError(legacy *message.Error) *legacyV2Error {
	if legacy == nil {
		return nil
	}
	result := &legacyV2Error{Type: legacy.Name}
	result.Message, _ = legacy.Data["message"].(string)
	result.Status = legacyErrorNumber(legacy.Data["statusCode"], 100, 599)
	result.RetryAfter = legacyErrorNumber(legacy.Data["retryAfterMs"], 0, 1<<53-1)
	if body, ok := legacy.Data["responseBody"].(string); ok {
		result.Response = map[string]string{"body": body}
	}
	return result
}

func legacyErrorNumber(value any, minValue, maxValue int64) *int64 {
	var number float64
	switch value := value.(type) {
	case float64:
		number = value
	case int:
		number = float64(value)
	case int64:
		number = float64(value)
	case json.Number:
		var err error
		number, err = value.Float64()
		if err != nil {
			return nil
		}
	default:
		return nil
	}
	if number < float64(minValue) || number > float64(maxValue) || number != math.Trunc(number) {
		return nil
	}
	result := int64(number)
	return &result
}

type legacyV2Tool struct {
	Type     string            `json:"type"`
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Executed *bool             `json:"executed,omitempty"`
	State    legacyV2ToolState `json:"state"`
	Time     legacyV2Time      `json:"time"`
}

type legacyV2ToolState struct {
	Status   string          `json:"status"`
	Input    any             `json:"input"`
	Content  []any           `json:"content,omitempty"`
	Error    *legacyV2Error  `json:"error,omitempty"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// Keep input and metadata numbers intact during the conversion of tool state.
type legacyToolState struct {
	Status   string          `json:"status"`
	Input    json.RawMessage `json:"input"`
	Output   *string         `json:"output"`
	Error    *string         `json:"error"`
	Metadata json.RawMessage `json:"metadata"`
	Time     struct {
		Start *int64 `json:"start"`
		End   *int64 `json:"end"`
	} `json:"time"`
	Attachments []message.FilePart `json:"attachments"`
}

func projectLegacyTool(part *message.ToolPart, created int64, hasCreated bool) (legacyV2Tool, error) {
	var legacy legacyToolState
	if err := json.Unmarshal(part.State, &legacy); err != nil {
		return legacyV2Tool{}, fmt.Errorf("decode state: %w", err)
	}
	state, err := projectLegacyToolState(legacy)
	if err != nil {
		return legacyV2Tool{}, err
	}
	if !hasCreated {
		return legacyV2Tool{}, fmt.Errorf("missing tool creation time")
	}
	result := legacyV2Tool{
		Type: "tool", ID: part.CallID, Name: part.Tool, State: state,
		Time: legacyV2Time{Created: created, Ran: legacy.Time.Start, Completed: legacy.Time.End},
	}
	if legacy.Status == message.ToolPending || legacy.Status == message.ToolRunning {
		result.Time = legacyV2Time{Created: created}
		if legacy.Time.Start != nil {
			result.Time.Created = *legacy.Time.Start
		}
	}
	// The native tool event's executed flag reflects provider execution:
	// the stock local shell tool reports false even after its result.
	if providerExecuted, ok := part.Metadata["providerExecuted"].(bool); ok {
		result.Executed = &providerExecuted
	}
	return result, nil
}

func projectLegacyToolState(legacy legacyToolState) (legacyV2ToolState, error) {
	state := legacyV2ToolState{Status: legacy.Status, Metadata: legacy.Metadata}
	input := legacy.Input
	if len(input) == 0 || string(input) == "null" {
		input = json.RawMessage(`{}`)
	}
	if input[0] != '{' {
		return legacyV2ToolState{}, fmt.Errorf("tool input must be an object")
	}
	state.Input = input
	if string(state.Metadata) == "null" {
		state.Metadata = nil
	}
	if len(state.Metadata) > 0 && state.Metadata[0] != '{' {
		return legacyV2ToolState{}, fmt.Errorf("tool metadata must be an object")
	}

	switch legacy.Status {
	case message.ToolPending, message.ToolRunning:
		// Like the released migrator, settle tool work on projection. The
		// old process, including pending questions, cannot finish in V2.
		state.Status = "error"
		state.Error = &legacyV2Error{Type: "tool.interrupted", Message: "Tool execution was interrupted before V2 migration"}
	case message.ToolCompleted:
		state.Content = projectLegacyToolContent(legacy)
		if len(state.Content) == 0 {
			return legacyV2ToolState{}, fmt.Errorf("completed tool has no result content")
		}
	case message.ToolError:
		if legacy.Error == nil {
			return legacyV2ToolState{}, fmt.Errorf("failed tool has no error text")
		}
		state.Error = &legacyV2Error{Type: "ToolError", Message: *legacy.Error}
		// Legacy interrupted calls can persist their partial output in
		// metadata. This is the same field the legacy model replay reads.
		var interrupted struct {
			Interrupted bool    `json:"interrupted"`
			Output      *string `json:"output"`
		}
		if json.Unmarshal(state.Metadata, &interrupted) == nil && interrupted.Interrupted && interrupted.Output != nil {
			state.Content = []any{legacyV2Text{Type: "text", Text: *interrupted.Output}}
		}
	default:
		return legacyV2ToolState{}, fmt.Errorf("unsupported legacy tool status %q", legacy.Status)
	}
	return state, nil
}

func projectLegacyToolContent(legacy legacyToolState) []any {
	var content []any
	if legacy.Output != nil && *legacy.Output != "" {
		content = append(content, legacyV2Text{Type: "text", Text: *legacy.Output})
	}
	for _, file := range legacy.Attachments {
		if file.URL == "" || file.MIME == "" {
			continue
		}
		item := map[string]string{"type": "file", "uri": file.URL, "mime": file.MIME}
		if file.Filename != "" {
			item["name"] = file.Filename
		}
		content = append(content, item)
	}
	if len(content) == 0 && legacy.Output != nil {
		// An empty result is valid legacy output. V2 requires at least
		// one content item for completed tools.
		content = append(content, legacyV2Text{Type: "text", Text: *legacy.Output})
	}
	return content
}
