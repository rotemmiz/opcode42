package v2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/coder/websocket"
)

// PTYInfo describes a released standard terminal and its retained exit status.
type PTYInfo struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Command  string   `json:"command"`
	Args     []string `json:"args"`
	CWD      string   `json:"cwd"`
	Status   string   `json:"status"`
	PID      int      `json:"pid"`
	ExitCode *int     `json:"exitCode"`
}

// PTYCreate allows choosing a shell, arguments, directory, and environment.
type PTYCreate struct {
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	CWD     string            `json:"cwd,omitempty"`
	Title   string            `json:"title,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// PTYSize is the visible terminal grid.
type PTYSize struct {
	Rows int `json:"rows"`
	Cols int `json:"cols"`
}

func locationQuery(directory string) url.Values {
	query := url.Values{}
	setString(query, "location[directory]", directory)
	return query
}

// CreatePTY launches a scoped native terminal.
func (c *Client) CreatePTY(ctx context.Context, directory string, opts PTYCreate) (PTYInfo, error) {
	var response envelope[PTYInfo]
	err := c.json(ctx, http.MethodPost, locationQuery(directory), opts, &response, "api", "pty")
	return response.Data, err
}

// PTY retrieves a scoped native terminal, including status after exit.
func (c *Client) PTY(ctx context.Context, directory, id string) (PTYInfo, error) {
	var response envelope[PTYInfo]
	if err := validateID(id); err != nil {
		return response.Data, err
	}
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "pty", id)
	return response.Data, err
}

// ResizePTY changes the standard PTY grid while retaining the same shell.
func (c *Client) ResizePTY(ctx context.Context, directory, id string, size PTYSize) (PTYInfo, error) {
	var response envelope[PTYInfo]
	if err := validateID(id); err != nil {
		return response.Data, err
	}
	body := struct {
		Size PTYSize `json:"size"`
	}{size}
	err := c.json(ctx, http.MethodPut, locationQuery(directory), body, &response, "api", "pty", id)
	return response.Data, err
}

// DeletePTY closes and removes a scoped standard terminal.
func (c *Client) DeletePTY(ctx context.Context, directory, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	return c.requestJSON(ctx, http.MethodDelete, locationQuery(directory), nil, nil, http.StatusNoContent,
		"api", "pty", id)
}

// PTYFrame holds terminal output or the server's absolute offset after replay.
// The standard PTY cursor counts UTF-16 code units in the released server.
type PTYFrame struct {
	Text   []byte
	Cursor *int64
}

// PTYConn owns a standard V2 WebSocket. Read frames in order and Close after use.
type PTYConn struct {
	socket *websocket.Conn
}

// ConnectPTY obtains a fresh single-use ticket and reconnects to a standard PTY.
// Omit cursor to replay retained output. A value of -1 starts at the live end.
func (c *Client) ConnectPTY(ctx context.Context, directory, id string, cursor *int64) (*PTYConn, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	if cursor != nil && *cursor < -1 {
		return nil, errors.New("PTY cursor must be -1 or a nonnegative offset")
	}
	req, err := c.request(ctx, http.MethodPost, locationQuery(directory), nil, "api", "pty", id, "connect-token")
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Opencode-Ticket", "1")
	var ticket struct {
		Data struct {
			Ticket string `json:"ticket"`
		} `json:"data"`
		Location LocationReference `json:"location"`
	}
	if err := c.sendJSON(req, &ticket, http.StatusOK); err != nil {
		return nil, err
	}
	if ticket.Data.Ticket == "" || ticket.Location.Directory == "" {
		return nil, ErrProtocol
	}
	query := locationQuery(ticket.Location.Directory)
	query.Set("ticket", ticket.Data.Ticket)
	if cursor != nil {
		query.Set("cursor", strconv.FormatInt(*cursor, 10))
	}
	req, err = c.request(ctx, http.MethodGet, query, nil, "api", "pty", id, "connect")
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme == "https" {
		req.URL.Scheme = "wss"
	} else {
		req.URL.Scheme = "ws"
	}
	// The WebSocket upgrade is authorized only by its short-lived ticket.
	socket, response, err := websocket.Dial(ctx, req.URL.String(), &websocket.DialOptions{HTTPClient: &c.stream})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		if response != nil {
			return nil, &HTTPError{StatusCode: response.StatusCode}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not connect the OpenCode V2 terminal socket")
	}
	socket.SetReadLimit(4 << 20)
	return &PTYConn{socket: socket}, nil
}

// Read yields text and binary 0x00-prefixed cursor messages in socket order.
func (p *PTYConn) Read(ctx context.Context) (PTYFrame, error) {
	for {
		kind, data, err := p.socket.Read(ctx)
		if err != nil {
			return PTYFrame{}, err
		}
		if kind == websocket.MessageText {
			return PTYFrame{Text: data}, nil
		}
		if len(data) > 1 && data[0] == 0 {
			var control struct {
				Cursor *int64 `json:"cursor"`
			}
			if json.Unmarshal(data[1:], &control) == nil && control.Cursor != nil && *control.Cursor >= 0 {
				return PTYFrame{Cursor: control.Cursor}, nil
			}
		}
	}
}

// Write sends binary terminal input, including control and Unicode sequences.
func (p *PTYConn) Write(ctx context.Context, input []byte) error {
	return p.socket.Write(ctx, websocket.MessageBinary, input)
}

// Close releases the connection and leaves the standard PTY available to resume.
func (p *PTYConn) Close() error { return p.socket.CloseNow() }
