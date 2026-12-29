package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

const questionToolName = "question"

var errQuestionDismissed = promptFault{Type: "aborted", Message: "The user dismissed this question"}

type modelQuestion struct {
	Question *string          `json:"question"`
	Header   *string          `json:"header"`
	Options  []questionOption `json:"options"`
	Multiple bool             `json:"multiple"`
}

type questionOption struct {
	Label       *string `json:"label"`
	Description *string `json:"description"`
}

func questionToolDefinition() llm.ToolDefinition {
	object := func(properties map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	option := object(map[string]any{
		"label": text("Display text (1-5 words, concise)"), "description": text("Explanation of choice"),
	}, "label", "description")
	question := object(map[string]any{
		"question": text("Complete question"),
		"header":   text("Very short label (max 30 chars)"),
		"options":  map[string]any{"type": "array", "items": option, "description": "Available choices"},
		"multiple": map[string]any{"type": "boolean"},
	}, "question", "header", "options")
	return llm.ToolDefinition{
		Name: questionToolName,
		Description: "Ask the user to clarify a requirement or choose how to proceed. Provide labeled options. " +
			"The form also accepts a custom answer. Set multiple to true to allow multiple selections.",
		InputSchema: object(map[string]any{"questions": map[string]any{
			"type": "array", "minItems": 1, "items": question, "description": "Questions to ask",
		}}, "questions"),
	}
}

func (tools *promptTools) askQuestion(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	var input struct {
		Questions []modelQuestion `json:"questions"`
	}
	raw := span.State.Input
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return nil, nil, invalidToolArgument(questionToolName, "questions", err.Error(), raw)
	}
	if input.Questions == nil {
		return nil, nil, invalidToolArgument(questionToolName, "questions", "Expected array", raw)
	}
	if len(input.Questions) == 0 {
		return nil, nil, invalidToolArgument(questionToolName, "questions", "Expected a value with a length of at least 1", raw)
	}
	fields := make([]formField, len(input.Questions))
	for i, question := range input.Questions {
		if question.Question == nil || question.Header == nil || question.Options == nil {
			return nil, nil, invalidToolArgument(questionToolName, fmt.Sprintf("questions.%d", i), "Expected question, header, and options", raw)
		}
		options := make([]formOption, len(question.Options))
		for j, option := range question.Options {
			if option.Label == nil || option.Description == nil {
				return nil, nil, invalidToolArgument(questionToolName, fmt.Sprintf("questions.%d.options.%d", i, j), "Expected label and description", raw)
			}
			options[j] = formOption{Value: *option.Label, Label: *option.Label, Description: option.Description}
		}
		fieldType := "string"
		if question.Multiple {
			fieldType = "multiselect"
		}
		fields[i] = formField{Key: fmt.Sprintf("q%d", i), Type: fieldType, Title: question.Header,
			Description: question.Question, Options: &options, Custom: new(true)}
	}
	decision, err := tools.permissions.authorize(ctx, turn.row.ID, permissionInput{
		Action: questionToolName, Resources: []string{"*"}, Agent: &agent,
		Source: &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID},
	})
	if err != nil {
		return nil, nil, err
	}
	if decision.Effect != permissionAllow {
		if decision.Declined && decision.Message == "" {
			return nil, nil, errToolDeclined
		}
		if decision.Message == "" {
			return nil, nil, shellToolFault("Permission denied: question")
		}
		return nil, nil, promptFault{Type: "permission.rejected", Message: decision.Message}
	}
	metadata, _ := json.Marshal(map[string]any{"kind": "question", "tool": map[string]string{"messageID": messageID, "id": span.ID}})
	state, err := tools.forms.ask(ctx, formScope{sessionID: turn.row.ID, directory: turn.row.Directory},
		formCreatePayload{Title: "Questions", Metadata: metadata, Fields: fields})
	if err != nil {
		return nil, nil, err
	}
	if state.Status == formCancelled {
		if state.Message != nil {
			return nil, nil, shellToolFault("%s", *state.Message)
		}
		return nil, nil, errQuestionDismissed
	}
	answers := make([][]string, len(fields))
	formatted := make([]string, len(fields))
	for i, field := range fields {
		choices := []string{}
		switch value := (*state.Answer)[field.Key].(type) {
		case string:
			choices = append(choices, value)
		case []any:
			for _, item := range value {
				choices = append(choices, item.(string)) // The form reply schema validates each selection.
			}
		}
		answers[i] = choices
		answer := "Unanswered"
		if len(choices) != 0 {
			answer = strings.Join(choices, ", ")
		}
		formatted[i] = fmt.Sprintf("\"%s\"=\"%s\"", *field.Description, answer)
	}
	text := "User has answered your questions: " + strings.Join(formatted, ", ") + ". You can now continue with the user's answers in mind."
	content, err := shellTextContent([]string{text})
	return content, map[string]any{"answers": answers, "truncated": false}, err
}
