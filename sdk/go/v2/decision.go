package v2

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
)

// PermissionRequest is a pending action owned by a specific session.
type PermissionRequest struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionID"`
	Action    string          `json:"action"`
	Resources []string        `json:"resources"`
	Save      []string        `json:"save"`
	Metadata  json.RawMessage `json:"metadata"`
	Source    json.RawMessage `json:"source"`
}

// PermissionDecision is the action taken on a pending permission request.
type PermissionDecision string

// Permission decisions supported by the native reply endpoint.
const (
	AllowOnce   PermissionDecision = "once"
	AllowAlways PermissionDecision = "always"
	Reject      PermissionDecision = "reject"
)

// Permissions reads pending permissions in a workspace, including child owners.
func (c *Client) Permissions(ctx context.Context, directory string) ([]PermissionRequest, error) {
	var response envelope[[]PermissionRequest]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "permission", "request")
	return response.Data, err
}

// ReplyPermission settles the request on its owning session.
func (c *Client) ReplyPermission(ctx context.Context, session, id string, decision PermissionDecision, message string) error {
	if err := validateID(session); err != nil {
		return err
	}
	if err := validateID(id); err != nil {
		return err
	}
	body := struct {
		Decision PermissionDecision `json:"decision"`
		Message  string             `json:"message,omitempty"`
	}{decision, message}
	return c.noContent(ctx, http.MethodPost, body, "api", "session", session, "permission", id, "reply")
}

// Form is a pending or settled native typed decision.
type Form struct {
	ID        string      `json:"id"`
	SessionID string      `json:"sessionID"`
	Title     string      `json:"title"`
	Fields    []FormField `json:"fields"`
	State     struct {
		Status  string                     `json:"status"`
		Answer  map[string]json.RawMessage `json:"answer"`
		Message string                     `json:"message"`
	} `json:"state"`
}

// FormField describes one field and any conditions affecting its visibility.
type FormField struct {
	Key         string          `json:"key"`
	Type        string          `json:"type"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Placeholder string          `json:"placeholder"`
	Required    bool            `json:"required"`
	Hidden      bool            `json:"hidden"`
	Default     json.RawMessage `json:"default"`
	Conditions  []FormCondition `json:"when"`
	Options     []FormOption    `json:"options"`
	Custom      bool            `json:"custom"`
	Minimum     *float64        `json:"minimum"`
	Maximum     *float64        `json:"maximum"`
	MinLength   *int            `json:"minLength"`
	MaxLength   *int            `json:"maxLength"`
	MinItems    *int            `json:"minItems"`
	MaxItems    *int            `json:"maxItems"`
	Format      string          `json:"format"`
	URL         string          `json:"url"`
}

// UnmarshalJSON keeps numeric bounds as float pointers, including the V2
// string encodings of non-finite bounds.
func (f *FormField) UnmarshalJSON(data []byte) error {
	type field FormField
	decoded := struct {
		*field
		Minimum *formNumericBound `json:"minimum"`
		Maximum *formNumericBound `json:"maximum"`
	}{
		field:   (*field)(f),
		Minimum: (*formNumericBound)(f.Minimum),
		Maximum: (*formNumericBound)(f.Maximum),
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	f.Minimum = (*float64)(decoded.Minimum)
	f.Maximum = (*float64)(decoded.Maximum)
	return nil
}

type formNumericBound float64

func (b *formNumericBound) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || data[0] != '"' {
		return json.Unmarshal(data, (*float64)(b))
	}
	var token string
	if err := json.Unmarshal(data, &token); err != nil {
		return err
	}
	switch token {
	case "Infinity":
		*b = formNumericBound(math.Inf(1))
	case "-Infinity":
		*b = formNumericBound(math.Inf(-1))
	case "NaN":
		*b = formNumericBound(math.NaN())
	default:
		return errors.New("invalid OpenCode form numeric bound")
	}
	return nil
}

// FormCondition compares a preceding answer to a typed scalar.
type FormCondition struct {
	Key      string          `json:"key"`
	Operator string          `json:"op"`
	Value    json.RawMessage `json:"value"`
}

// FormOption is a displayed choice with its submitted string value.
type FormOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

// Forms reads pending typed forms in a workspace.
func (c *Client) Forms(ctx context.Context, directory string) ([]Form, error) {
	var response envelope[[]Form]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "form")
	return response.Data, err
}

// ReplyForm sends answers keyed by field ID to the owning session.
func (c *Client) ReplyForm(ctx context.Context, session, id string, answer map[string]any) error {
	route, err := formRoute(session, id)
	if err != nil {
		return err
	}
	body := struct {
		Answer map[string]any `json:"answer"`
	}{answer}
	if body.Answer == nil {
		body.Answer = map[string]any{}
	}
	return c.noContent(ctx, http.MethodPost, body, append(route, "reply")...)
}

// CancelForm dismisses an unanswered form on the owning session.
func (c *Client) CancelForm(ctx context.Context, session, id string) error {
	route, err := formRoute(session, id)
	if err != nil {
		return err
	}
	return c.noContent(ctx, http.MethodDelete, nil, route...)
}

func formRoute(session, id string) ([]string, error) {
	for _, segment := range []string{session, id} {
		if err := validateID(segment); err != nil {
			return nil, err
		}
	}
	return []string{"api", "session", session, "form", id}, nil
}

// Visible reports whether the field's conditions match the current answers.
func (f FormField) Visible(answers map[string]any) bool {
	if f.Hidden {
		return false
	}
	for _, cond := range f.Conditions {
		answer, exists := answers[cond.Key]
		if !exists || answer == nil {
			return false
		}
		var expected any
		if json.Unmarshal(cond.Value, &expected) != nil {
			return false
		}
		equal := func(value any) bool {
			switch expected := expected.(type) {
			case string:
				text, ok := value.(string)
				return ok && text == expected
			case bool:
				boolean, ok := value.(bool)
				return ok && boolean == expected
			case float64:
				if integer, ok := value.(int64); ok {
					return float64(integer) == expected
				}
				number, ok := value.(float64)
				return ok && number == expected
			default:
				return false
			}
		}
		matched := equal(answer)
		if options, ok := answer.([]string); ok {
			matched = slices.ContainsFunc(options, func(value string) bool { return equal(value) })
		}
		switch cond.Operator {
		case "eq":
			if !matched {
				return false
			}
		case "neq":
			if matched {
				return false
			}
		default:
			return false
		}
	}
	return true
}
