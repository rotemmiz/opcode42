package v2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// SessionCreate carries the optional idempotency ID and canonical workspace.
type SessionCreate struct {
	ID       string             `json:"id,omitempty"`
	Title    string             `json:"title,omitempty"`
	ParentID string             `json:"parentID,omitempty"`
	Location *LocationReference `json:"location,omitempty"`
}

// LocationReference addresses a workspace directory on the server.
type LocationReference struct {
	Directory   string `json:"directory"`
	WorkspaceID string `json:"workspaceID,omitempty"`
}

// CreateSession creates or returns an existing session with the same supplied ID.
func (c *Client) CreateSession(ctx context.Context, input SessionCreate) (Session, error) {
	var response envelope[Session]
	err := c.json(ctx, http.MethodPost, nil, input, &response, "api", "session")
	return response.Data, err
}

// SessionUpdate changes fields present in the native patch.
type SessionUpdate struct {
	Title    *string `json:"title,omitempty"`
	Archived *bool   `json:"archived,omitempty"`
}

// UpdateSession applies a title or archive change.
func (c *Client) UpdateSession(ctx context.Context, session string, input SessionUpdate) error {
	if err := validateID(session); err != nil {
		return err
	}
	return c.noContent(ctx, http.MethodPatch, input, "api", "session", session)
}

// DeleteSession removes a session and its descendants.
func (c *Client) DeleteSession(ctx context.Context, session string) error {
	if err := validateID(session); err != nil {
		return err
	}
	return c.noContent(ctx, http.MethodDelete, nil, "api", "session", session)
}

// Delivery selects whether to steer the current agent or queue the next turn.
type Delivery string

// Inbox delivery modes supported by the native session endpoints.
const (
	Steer Delivery = "steer"
	Queue Delivery = "queue"
)

// Prompt is admitted to a native V2 session inbox. Reuse ID on retries.
type Prompt struct {
	ID       string       `json:"id,omitempty"`
	Text     string       `json:"text"`
	Files    []PromptFile `json:"files,omitempty"`
	Delivery Delivery     `json:"delivery,omitempty"`
	Resume   *bool        `json:"resume,omitempty"`
}

// PromptFile references a server file, existing media, or inline data URL.
type PromptFile struct {
	URI     string   `json:"uri"`
	Name    string   `json:"name,omitempty"`
	Mention *Mention `json:"mention,omitempty"`
}

// Mention identifies the visible file reference inside the submitted text.
type Mention struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Text  string `json:"text"`
}

// InboxItem is a prompt or control item admitted to the server queue.
type InboxItem struct {
	ID        string   `json:"id"`
	SessionID string   `json:"sessionID"`
	Type      string   `json:"type"`
	Delivery  Delivery `json:"delivery"`
	Time      struct {
		Created float64 `json:"created"`
	} `json:"time"`
	Payload InboxPayload `json:"payload"`
}

// InboxPayload exposes prompt text and keeps control items' opaque native payloads.
type InboxPayload struct {
	Text string          `json:"text"`
	Raw  json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes an inbox item using its type discriminator.
func (item *InboxItem) UnmarshalJSON(data []byte) error {
	type fields InboxItem
	var wire struct {
		*fields
		Payload json.RawMessage `json:"payload"`
	}
	wire.fields = (*fields)(item)
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	item.Payload = InboxPayload{}
	if item.Type == "user" || item.Type == "synthetic" {
		return json.Unmarshal(wire.Payload, &item.Payload)
	}
	item.Payload.Raw = wire.Payload
	return nil
}

// MarshalJSON preserves the native payload of a decoded control item.
func (payload InboxPayload) MarshalJSON() ([]byte, error) {
	if len(payload.Raw) > 0 {
		return payload.Raw, nil
	}
	type fields InboxPayload
	return json.Marshal(fields(payload))
}

// AdmitPrompt submits a native prompt and returns its durable inbox identity.
func (c *Client) AdmitPrompt(ctx context.Context, session string, input Prompt) (InboxItem, error) {
	var response envelope[InboxItem]
	if err := validateID(session); err != nil {
		return response.Data, err
	}
	if err := c.requestJSONLimited(ctx, http.MethodPost, nil, input, &response, http.StatusOK,
		maxAttachmentResponse, "api", "session", session, "prompt"); err != nil {
		return response.Data, err
	}
	item := response.Data
	if item.SessionID != session || item.Type != "user" || item.ID == "" || (input.ID != "" && input.ID != item.ID) {
		return InboxItem{}, ErrProtocol
	}
	return item, nil
}

// Inbox lists admitted items still awaiting delivery.
func (c *Client) Inbox(ctx context.Context, session string) ([]InboxItem, error) {
	var response envelope[[]InboxItem]
	if err := validateID(session); err != nil {
		return nil, err
	}
	err := c.requestJSONLimited(ctx, http.MethodGet, nil, nil, &response, http.StatusOK,
		maxAttachmentResponse, "api", "session", session, "inbox")
	return response.Data, err
}

// SetDelivery changes when an undelivered item will be delivered.
func (c *Client) SetDelivery(ctx context.Context, session, item string, delivery Delivery) error {
	if err := validateID(session); err != nil {
		return err
	}
	if err := validateID(item); err != nil {
		return err
	}
	body := struct {
		Delivery Delivery `json:"delivery"`
	}{delivery}
	return c.noContent(ctx, http.MethodPatch, body, "api", "session", session, "inbox", item)
}

// CancelPrompt removes an undelivered item from the session inbox.
func (c *Client) CancelPrompt(ctx context.Context, session, item string) error {
	if err := validateID(session); err != nil {
		return err
	}
	if err := validateID(item); err != nil {
		return err
	}
	return c.noContent(ctx, http.MethodDelete, nil, "api", "session", session, "inbox", item)
}

// Compact queues a context compaction using the session's selected model.
func (c *Client) Compact(ctx context.Context, session, id string, delivery Delivery) (InboxItem, error) {
	var response envelope[InboxItem]
	if err := validateID(session); err != nil {
		return response.Data, err
	}
	if id != "" {
		if err := validateID(id); err != nil {
			return response.Data, err
		}
	}
	body := struct {
		ID       string   `json:"id,omitempty"`
		Delivery Delivery `json:"delivery,omitempty"`
	}{id, delivery}
	err := c.json(ctx, http.MethodPost, nil, body, &response, "api", "session", session, "compact")
	return response.Data, err
}

// RunShell records and runs a shell command in the owning session's workspace.
func (c *Client) RunShell(ctx context.Context, session, id, command string) error {
	if err := validateID(session); err != nil {
		return err
	}
	if id != "" {
		if err := validateID(id); err != nil {
			return err
		}
	}
	body := struct {
		ID      string `json:"id,omitempty"`
		Command string `json:"command"`
	}{id, command}
	return c.noContent(ctx, http.MethodPost, body, "api", "session", session, "shell")
}

// SelectModel changes the session's model and optional variant.
func (c *Client) SelectModel(ctx context.Context, session string, model Model) error {
	if err := validateID(session); err != nil {
		return err
	}
	body := struct {
		Model Model `json:"model"`
	}{model}
	return c.noContent(ctx, http.MethodPost, body, "api", "session", session, "model")
}

// SelectAgent changes the session's active agent.
func (c *Client) SelectAgent(ctx context.Context, session, agent string) error {
	if err := validateID(session); err != nil {
		return err
	}
	body := struct {
		Agent string `json:"agent"`
	}{agent}
	return c.noContent(ctx, http.MethodPost, body, "api", "session", session, "agent")
}

// Interrupt requests that the current turn stops, optionally starting the next queued turn.
func (c *Client) Interrupt(ctx context.Context, session string, resume bool) (bool, error) {
	if err := validateID(session); err != nil {
		return false, err
	}
	var result struct {
		Interrupted bool `json:"interrupted"`
	}
	var query url.Values
	if resume {
		query = url.Values{"resume": {"true"}}
	}
	err := c.json(ctx, http.MethodPost, query, nil, &result, "api", "session", session, "interrupt")
	return result.Interrupted, err
}

// ActiveSession is a server execution state for a running or retrying session.
type ActiveSession struct {
	Type    string `json:"type"`
	Attempt int    `json:"attempt"`
}

// ActiveSessions reports the execution state of current active sessions.
func (c *Client) ActiveSessions(ctx context.Context) (map[string]ActiveSession, error) {
	var response envelope[map[string]ActiveSession]
	err := c.json(ctx, http.MethodGet, nil, nil, &response, "api", "session", "active")
	return response.Data, err
}
