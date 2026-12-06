package v2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

// ServerInfo is the native discovery response from /api/info.
type ServerInfo struct {
	Version string   `json:"version"`
	PID     *int64   `json:"pid"`
	URLs    []string `json:"urls"`
	Paths   struct {
		Tmp string `json:"tmp"`
	} `json:"paths"`
	Capabilities *struct {
		PersistentPTY bool `json:"persistentPty"`
	} `json:"capabilities"`
}

// Info checks that this endpoint answers native V2 discovery with the supplied credentials.
func (c *Client) Info(ctx context.Context) (ServerInfo, error) {
	var info ServerInfo
	err := c.json(ctx, http.MethodGet, nil, nil, &info, "api", "info")
	var status *HTTPError
	if errors.As(err, &status) && (status.StatusCode == http.StatusNotFound ||
		status.StatusCode >= 300 && status.StatusCode < 400) {
		return info, ErrProtocol
	}
	if err == nil && (info.Version == "" || info.PID == nil || info.URLs == nil || info.Paths.Tmp == "") {
		err = ErrProtocol
	}
	return info, err
}

// Location is a directory resolved by the server, with its owning project.
type Location struct {
	Directory string `json:"directory"`
	Project   struct {
		ID        string `json:"id"`
		Directory string `json:"directory"`
		Canonical string `json:"canonical"`
	} `json:"project"`
}

// Location resolves a server-side path or the server's default directory.
func (c *Client) Location(ctx context.Context, directory string) (Location, error) {
	var location Location
	query := url.Values{}
	setString(query, "location[directory]", directory)
	err := c.json(ctx, http.MethodGet, query, nil, &location, "api", "location")
	return location, err
}

// Project describes a project returned by the native project list.
type Project struct {
	ID        string   `json:"id"`
	Canonical string   `json:"canonical"`
	Name      string   `json:"name"`
	VCS       string   `json:"vcs"`
	Sandboxes []string `json:"sandboxes"`
}

// Projects lists the known server projects.
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	var projects []Project
	err := c.json(ctx, http.MethodGet, nil, nil, &projects, "api", "project")
	return projects, err
}

// Session is a native Session.Info row.
type Session struct {
	ID        string         `json:"id"`
	ProjectID string         `json:"projectID"`
	ParentID  string         `json:"parentID"`
	Fork      *ForkOrigin    `json:"fork"`
	Title     string         `json:"title"`
	Agent     string         `json:"agent"`
	Outcome   string         `json:"outcome"`
	Cost      float64        `json:"cost"`
	Tokens    TokenUsage     `json:"tokens"`
	Model     *Model         `json:"model"`
	Revert    *SessionRevert `json:"revert"`
	Location  struct {
		Directory string `json:"directory"`
	} `json:"location"`
	Time struct {
		Created  float64  `json:"created"`
		Updated  float64  `json:"updated"`
		Archived *float64 `json:"archived"`
	} `json:"time"`
}

// ForkOrigin records the source and history boundary of a native fork.
type ForkOrigin struct {
	SessionID string `json:"sessionID"`
	Boundary  struct {
		Type      string `json:"type"`
		MessageID string `json:"messageID"`
	} `json:"boundary"`
}

// Model identifies the selected catalog model and its optional variant.
type Model struct {
	ProviderID string `json:"providerID"`
	ID         string `json:"id"`
	Variant    string `json:"variant,omitempty"`
}

// TokenUsage is cumulative session or message accounting.
type TokenUsage struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	Reasoning float64 `json:"reasoning"`
	Cache     struct {
		Read  float64 `json:"read"`
		Write float64 `json:"write"`
	} `json:"cache"`
}

// Message is a durable V2 transcript entry. Unknown content types remain
// available by their discriminator so callers can skip them independently.
type Message struct {
	ID      string           `json:"id"`
	Type    string           `json:"type"`
	Text    string           `json:"text"`
	Agent   string           `json:"agent"`
	Model   *Model           `json:"model"`
	Content []MessageContent `json:"content"`
	Files   []MessageFile    `json:"files"`
	Tokens  TokenUsage       `json:"tokens"`
	Error   *MessageError    `json:"error"`
	ShellID string           `json:"shellID"`
	Command string           `json:"command"`
	Status  string           `json:"status"`
	Exit    json.RawMessage  `json:"exit"`
	Output  *ShellOutput     `json:"output"`
	Time    struct {
		Created   float64  `json:"created"`
		Completed *float64 `json:"completed"`
	} `json:"time"`
}

// ShellOutput contains the merged shell output and its byte position.
type ShellOutput struct {
	Output    string `json:"output"`
	Cursor    int64  `json:"cursor"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated"`
}

// MessageContent includes transcript text, reasoning, and native tool calls.
type MessageContent struct {
	ID    string     `json:"id"`
	Type  string     `json:"type"`
	Text  string     `json:"text"`
	Name  string     `json:"name"`
	State *ToolState `json:"state"`
}

// ToolState retains the structured arguments, result and tool metadata.
type ToolState struct {
	Status   string            `json:"status"`
	Input    json.RawMessage   `json:"input"`
	Metadata json.RawMessage   `json:"metadata"`
	Content  []json.RawMessage `json:"content"`
	Error    *MessageError     `json:"error"`
}

// MessageFile is a user attachment containing base64 data.
type MessageFile struct {
	MIME string `json:"mime"`
	Name string `json:"name"`
	Data string `json:"data"`
}

// MessageError describes a failed assistant entry or tool result.
type MessageError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Cursor holds opaque links for the current page.
type Cursor struct {
	Previous string `json:"previous"`
	Next     string `json:"next"`
}

// Page is a native V2 list envelope.
type Page[T any] struct {
	Data   []T    `json:"data"`
	Cursor Cursor `json:"cursor"`
}

type envelope[T any] struct {
	Data T `json:"data"`
}

// SessionFilter applies to the first page. The cursor carries the established filter.
type SessionFilter struct {
	Directory string
	Project   string
	Search    string
	RootOnly  bool
	ParentID  string
	Archived  *bool
	Limit     int
	Cursor    string
}

// Sessions lists the newest sessions or advances an opaque page cursor.
func (c *Client) Sessions(ctx context.Context, filter SessionFilter) (Page[Session], error) {
	var page Page[Session]
	query := url.Values{}
	if filter.Cursor != "" {
		query.Set("cursor", filter.Cursor)
	} else {
		query.Set("order", "desc")
		setString(query, "directory", filter.Directory)
		setString(query, "project", filter.Project)
		setString(query, "search", filter.Search)
		setLimit(query, filter.Limit)
		if filter.RootOnly {
			query.Set("parentID", "null")
		} else {
			setString(query, "parentID", filter.ParentID)
		}
		if filter.Archived != nil {
			query.Set("archived", strconv.FormatBool(*filter.Archived))
		}
	}
	err := c.json(ctx, http.MethodGet, query, nil, &page, "api", "session")
	return page, err
}

// Session reads a session directly, independent of which list page is visible.
func (c *Client) Session(ctx context.Context, id string) (Session, error) {
	var response envelope[Session]
	if err := validateID(id); err != nil {
		return response.Data, err
	}
	err := c.json(ctx, http.MethodGet, nil, nil, &response, "api", "session", id)
	return response.Data, err
}

// BackgroundSubagents releases synchronous children to continue in the background.
func (c *Client) BackgroundSubagents(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	return c.noContent(ctx, http.MethodPost, nil, "api", "session", id, "background")
}

// Fork makes a full fork when before is empty or forks before that message.
func (c *Client) Fork(ctx context.Context, id, before string) (Session, error) {
	var response envelope[Session]
	if err := validateID(id); err != nil {
		return response.Data, err
	}
	if before != "" {
		if err := validateID(before); err != nil {
			return response.Data, err
		}
	}
	body := struct {
		Before string `json:"before,omitempty"`
	}{before}
	err := c.json(ctx, http.MethodPost, nil, body, &response, "api", "session", id, "fork")
	return response.Data, err
}

// MessageFilter selects native history. Subsequent reads preserve the requested Type.
type MessageFilter struct {
	Limit  int
	Cursor string
	Type   string
}

// Messages reads the latest history page or fetches the preceding page.
func (c *Client) Messages(ctx context.Context, id string, filter MessageFilter) (Page[Message], error) {
	var page Page[Message]
	if err := validateID(id); err != nil {
		return page, err
	}
	query := url.Values{}
	setString(query, "type", filter.Type)
	setLimit(query, filter.Limit)
	if filter.Cursor != "" {
		query.Set("cursor", filter.Cursor)
	} else {
		query.Set("order", "desc")
	}
	request, err := c.request(ctx, http.MethodGet, query, nil, "api", "session", id, "message")
	if err != nil {
		return page, err
	}
	err = c.sendJSONLimited(request, &page, http.StatusOK, maxAttachmentResponse)
	return page, err
}

// Message reads one durable message from its owning session.
func (c *Client) Message(ctx context.Context, session, id string) (Message, error) {
	var response envelope[Message]
	for _, identifier := range []string{session, id} {
		if err := validateID(identifier); err != nil {
			return response.Data, err
		}
	}
	request, err := c.request(ctx, http.MethodGet, nil, nil, "api", "session", session, "message", id)
	if err != nil {
		return response.Data, err
	}
	err = c.sendJSONLimited(request, &response, http.StatusOK, maxAttachmentResponse)
	return response.Data, err
}

func setString(query url.Values, key, value string) {
	if value != "" {
		query.Set(key, value)
	}
}

func setLimit(query url.Values, limit int) {
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
}
