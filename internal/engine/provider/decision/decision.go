// Package decision adapts native decision model responses to the V2 result.
package decision

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
)

type requestPart struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
	MIME  string          `json:"mime,omitempty"`
	Data  string          `json:"data,omitempty"`
	Name  *string         `json:"name,omitempty"`
}

type choiceOption struct {
	Value       any     `json:"value"`
	Description *string `json:"description,omitempty"`
}

type scoreLevel struct {
	Label       string  `json:"label"`
	Description *string `json:"description,omitempty"`
}

type question struct {
	Type         string            `json:"type"`
	Name         string            `json:"name"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria,omitempty"`
	Choices      []choiceOption    `json:"choices,omitempty"`
	Levels       []scoreLevel      `json:"levels,omitempty"`
}

// Input contains the evidence and named questions in request order.
type Input struct {
	Parts     []requestPart `json:"input"`
	Questions []question    `json:"questions"`
}

type distributionItem struct {
	Value       any      `json:"value"`
	Label       *string  `json:"label,omitempty"`
	Probability *float64 `json:"probability"`
}

type responseAnswer struct {
	Type          string             `json:"type"`
	Name          string             `json:"name"`
	Probability   *float64           `json:"probability,omitempty"`
	Choice        any                `json:"choice,omitempty"`
	Score         *float64           `json:"score,omitempty"`
	Probabilities []distributionItem `json:"probabilities,omitempty"`
	Confidence    *float64           `json:"confidence,omitempty"`
	Reason        string             `json:"reason,omitempty"`
	Message       *string            `json:"message,omitempty"`
}

// Result contains the answers with reported usage and native metadata.
type Result struct {
	Answers []responseAnswer          `json:"answers"`
	Cost    *float64                  `json:"cost,omitempty"`
	Tokens  map[string]float64        `json:"tokens,omitempty"`
	Native  map[string]map[string]any `json:"native,omitempty"`
}

// Protocol selects the provider's native decision wire format.
type Protocol string

// Formats used by the bundled decision providers.
const (
	SystemOne     Protocol = "systemone"
	Google        Protocol = "google-decisions"
	OpenAI        Protocol = "openai-decisions"
	CloudflareRun Protocol = "workers-ai-run"
)

// Client shares the provider HTTP transport and holds the selected decision route.
type Client struct {
	HTTP        *openai.Client
	Protocol    Protocol
	Model       string
	MetadataKey string
	MediaInput  string
	Resolution  string
	Body        map[string]any
}

// InvalidInput identifies input the selected decision provider cannot accept.
type InvalidInput string

func (err InvalidInput) Error() string { return string(err) }

// Generate sends one request and validates the answers against its questions.
func (client Client) Generate(ctx context.Context, input Input) (Result, error) {
	body, err := client.requestBody(input)
	if err != nil {
		return Result{}, err
	}
	path := "/decisions"
	switch client.Protocol {
	case SystemOne:
		path = "/systemone"
	case CloudflareRun:
		path = ""
	}
	output, err := client.HTTP.PostJSON(ctx, path, body)
	if err != nil {
		return Result{}, err
	}
	return client.decode(output, input.Questions)
}

func (client Client) requestBody(input Input) (map[string]any, error) {
	switch client.Protocol {
	case OpenAI:
		return client.openAIBody(input)
	case Google:
		return client.googleBody(input)
	default:
		body, err := client.systemOneBody(input)
		if err != nil {
			return nil, err
		}
		if client.Protocol == CloudflareRun {
			return map[string]any{"model": client.Model, "input": body}, nil
		}
		body["model"] = client.Model
		return body, nil
	}
}

var errMismatchedAnswers = invalidOutput("Decision answers do not match the requested questions", 0)

func (client Client) decode(raw json.RawMessage, questions []question) (Result, error) {
	const systemOneName = "System One"
	name := systemOneName
	switch client.Protocol {
	case OpenAI:
		name = "OpenAI Decisions"
	case Google:
		name = "Google Decisions"
	case CloudflareRun:
		name = "Cloudflare Run"
		raw = runResult(raw)
	}
	var message struct {
		Model            *string                   `json:"model"`
		ID               *string                   `json:"id"`
		Provider         *string                   `json:"provider"`
		Usage            map[string]any            `json:"usage"`
		ProviderMetadata map[string]map[string]any `json:"provider_metadata"`
		Answers          json.RawMessage           `json:"answers"`
	}
	if err := json.Unmarshal(raw, &message); err != nil || (message.Model == nil && client.Protocol != Google) {
		return Result{}, malformed(name)
	}
	var answers map[string]responseAnswer
	var err error
	if client.Protocol == OpenAI {
		answers, err = decodeOpenAIAnswers(message.Answers, name)
	} else {
		answers, err = decodeKeyedAnswers(message.Answers, questions, name)
	}
	if err != nil {
		return Result{}, err
	}
	if len(answers) != len(questions) {
		if client.Protocol != OpenAI {
			return Result{}, invalidOutput(name+" answers do not match the requested questions", http.StatusOK)
		}
		return Result{}, errMismatchedAnswers
	}
	result := Result{Answers: make([]responseAnswer, 0, len(questions))}
	for _, question := range questions {
		answer, found := answers[question.Name]
		if !found && client.Protocol != OpenAI {
			return Result{}, invalidOutput(name+" answers do not match the requested questions", http.StatusOK)
		}
		if !found || !answer.matches(question) {
			return Result{}, errMismatchedAnswers
		}
		result.Answers = append(result.Answers, answer)
	}

	metadata := map[string]any{}
	if client.Protocol != Google {
		metadata["model"] = *message.Model
	}
	if message.Usage != nil {
		metadata["usage"] = message.Usage
		result.readUsage(message.Usage, client.Protocol)
	}
	if client.Protocol == SystemOne || client.Protocol == CloudflareRun {
		if message.ID != nil {
			metadata["responseId"] = *message.ID
		}
		if message.Provider != nil {
			metadata["provider"] = *message.Provider
		}
		for key, value := range message.ProviderMetadata[client.MetadataKey] {
			metadata[key] = value
		}
	}
	if len(metadata) != 0 {
		result.Native = map[string]map[string]any{client.MetadataKey: metadata}
	}
	return result, nil
}

func (result *Result) readUsage(usage map[string]any, protocol Protocol) {
	input, output := "input_tokens", "output_tokens"
	if protocol == Google {
		input, output = "total_input_tokens", "total_output_tokens"
	}
	result.Tokens = make(map[string]float64, 2)
	if value, ok := usage[input].(float64); ok {
		result.Tokens["input"] = value
	}
	if value, ok := usage[output].(float64); ok {
		result.Tokens["output"] = value
	}
	if cost, ok := usage["cost"].(float64); ok && cost >= 0 && protocol != Google {
		result.Cost = &cost
	}
}

func runResult(raw json.RawMessage) json.RawMessage {
	var document struct {
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &document) != nil {
		return nil
	}
	var run struct {
		State  string          `json:"state"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(document.Result, &run) == nil && run.State == "Completed" {
		return run.Result
	}
	return document.Result
}

func (answer responseAnswer) matches(question question) bool {
	if answer.Type == "error" {
		return true
	}
	if answer.Type != question.Type {
		return false
	}
	switch question.Type {
	case "choice":
		if !slices.ContainsFunc(question.Choices, func(choice choiceOption) bool { return choice.Value == answer.Choice }) {
			return false
		}
		expected := make([]any, len(question.Choices))
		for index, choice := range question.Choices {
			expected[index] = choice.Value
		}
		return matchesDistribution(expected, answer.Probabilities)
	case "score":
		if answer.Score == nil || *answer.Score < 0 || *answer.Score > float64(len(question.Levels)-1) {
			return false
		}
		expected := make([]any, len(question.Levels))
		for index := range question.Levels {
			expected[index] = float64(index)
		}
		return matchesDistribution(expected, answer.Probabilities)
	default:
		return true
	}
}

func matchesDistribution(expected []any, got []distributionItem) bool {
	if len(expected) != len(got) {
		return false
	}
	seen := make(map[any]bool, len(got))
	for _, item := range got {
		if !slices.Contains(expected, item.Value) || seen[item.Value] {
			return false
		}
		seen[item.Value] = true
	}
	return true
}

func probability(value *float64) bool {
	return value != nil && *value >= 0 && *value <= 1
}

func malformed(protocol string) error {
	return invalidOutput(fmt.Sprintf("%s returned an invalid response", protocol), http.StatusOK)
}

func invalidOutput(message string, status int) error {
	return llm.ProviderHTTPError{Status: status, Message: message, NoRetry: true}
}
