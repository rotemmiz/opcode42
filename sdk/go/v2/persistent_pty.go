package v2

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// PersistentPTYInfo describes a session-owned terminal and any reported exit status.
type PersistentPTYInfo struct {
	PTYInfo
	SessionID         string              `json:"sessionID"`
	UserTitle         *string             `json:"userTitle"`
	ForegroundProcess *string             `json:"foregroundProcess"`
	Size              PTYSize             `json:"size"`
	Output            PersistentPTYOutput `json:"output"`
}

// PersistentPTYOutput is the retained output range in bytes.
type PersistentPTYOutput struct {
	Head int64 `json:"head"`
	Tail int64 `json:"tail"`
}

// PersistentPTYCreate configures a terminal in the owning session's location.
type PersistentPTYCreate struct {
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args"`
	CWD     string            `json:"cwd,omitempty"`
	Title   string            `json:"title"`
	Env     map[string]string `json:"env"`
	Size    *PTYSize          `json:"size,omitempty"`
}

// PersistentPTYs lists the shells owned by one session, including exited shells.
func (c *Client) PersistentPTYs(ctx context.Context, sessionID string) ([]PersistentPTYInfo, error) {
	if err := validateID(sessionID); err != nil {
		return nil, err
	}
	var result envelope[[]PersistentPTYInfo]
	if err := c.json(ctx, http.MethodGet, nil, nil, &result, "api", "experimental", "session", sessionID, "terminal"); err != nil {
		return nil, err
	}
	if result.Data == nil {
		return nil, ErrProtocol
	}
	for _, row := range result.Data {
		if !validPersistentPTY(row) || row.SessionID != sessionID {
			return nil, ErrProtocol
		}
	}
	return result.Data, nil
}

// CreatePersistentPTY creates a shell for one session.
func (c *Client) CreatePersistentPTY(ctx context.Context, sessionID string, input PersistentPTYCreate) (PersistentPTYInfo, error) {
	var result envelope[PersistentPTYInfo]
	if err := validateID(sessionID); err != nil {
		return result.Data, err
	}
	if input.Size != nil && !validPersistentPTYSize(*input.Size) {
		return result.Data, errors.New("invalid persistent PTY size")
	}
	if input.Args == nil {
		input.Args = []string{}
	}
	if input.Env == nil {
		input.Env = map[string]string{}
	}
	err := c.json(ctx, http.MethodPost, nil, input, &result, "api", "experimental", "session", sessionID, "terminal")
	if err == nil && (!validPersistentPTY(result.Data) || result.Data.SessionID != sessionID) {
		err = ErrProtocol
	}
	return result.Data, err
}

// PersistentPTY fetches the grid, output range, and any exit status for a known ID.
func (c *Client) PersistentPTY(ctx context.Context, id string) (PersistentPTYInfo, error) {
	var result envelope[PersistentPTYInfo]
	if err := validateID(id); err != nil {
		return result.Data, err
	}
	err := c.json(ctx, http.MethodGet, nil, nil, &result, "api", "experimental", "persistent-pty", id)
	if err == nil && (!validPersistentPTY(result.Data) || result.Data.ID != id) {
		err = ErrProtocol
	}
	return result.Data, err
}

// DeletePersistentPTY stops and removes a running terminal. The released
// server can return 404 when removing a terminal that has already exited.
func (c *Client) DeletePersistentPTY(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	return c.noContent(ctx, http.MethodDelete, nil, "api", "experimental", "persistent-pty", id)
}

func validPersistentPTY(row PersistentPTYInfo) bool {
	return row.ID != "" && row.SessionID != "" && row.Args != nil && row.CWD != "" &&
		(row.Status == "running" || row.Status == "exited") && validPersistentPTYSize(row.Size) &&
		row.Output.Head >= 0 && row.Output.Head <= row.Output.Tail
}

func validPersistentPTYSize(size PTYSize) bool {
	return size.Rows > 0 && size.Rows <= 65535 && size.Cols > 0 && size.Cols <= 65535
}

// PersistentPTYRole is the requested or assigned role of an attachment.
type PersistentPTYRole string

// Persistent PTY roles expose controller input or observation only.
const (
	PersistentPTYController PersistentPTYRole = "controller"
	PersistentPTYObserver   PersistentPTYRole = "observer"
)

// ErrPersistentPTYNotController reports a write or resize without a live controller lease.
var ErrPersistentPTYNotController = errors.New("persistent PTY attachment is not the controller")

// PersistentPTYAttachOptions controls lease and replay. Cursor counts bytes
// from the start of PTY output. A zero Cursor replays from the retained head.
type PersistentPTYAttachOptions struct {
	SessionID    string
	AttachmentID string
	Role         PersistentPTYRole
	Cursor       int64
	Takeover     bool
}

// PersistentPTYReplay describes the replay range before live output.
type PersistentPTYReplay struct {
	RequestedOffset int64 `json:"requestedOffset"`
	AvailableOffset int64 `json:"availableOffset"`
	EndOffset       int64 `json:"endOffset"`
	Truncated       bool  `json:"truncated"`
}

// PersistentPTYAttachment is the server's negotiated attachment and lease.
type PersistentPTYAttachment struct {
	ID            string              `json:"attachmentID"`
	InputProtocol int                 `json:"inputProtocol"`
	Info          PersistentPTYInfo   `json:"info"`
	Role          PersistentPTYRole   `json:"role"`
	Generation    int64               `json:"generation"`
	Replay        PersistentPTYReplay `json:"replay"`
}

// PersistentPTYAttachError reports a server close before lease acquisition.
// Close code 4404 can mean an unavailable terminal or a refused controller lease.
type PersistentPTYAttachError struct {
	Code websocket.StatusCode
}

func (e *PersistentPTYAttachError) Error() string {
	return fmt.Sprintf("persistent PTY closed before attachment (code %d)", e.Code)
}

// PersistentPTYControllerChange identifies the controlling attachment, if any.
type PersistentPTYControllerChange struct {
	AttachmentID *string `json:"attachmentID"`
	Generation   int64   `json:"generation"`
}

// PersistentPTYResize contains the acknowledged dimensions and decoded checkpoint.
type PersistentPTYResize struct {
	PTYSize
	Generation int64  `json:"generation"`
	Checkpoint []byte `json:"checkpoint"`
}

// PersistentPTYExit contains the optional exit code and final byte offset.
type PersistentPTYExit struct {
	Code        *int  `json:"exitCode"`
	FinalOffset int64 `json:"finalOffset"`
}

// PersistentPTYFrame contains one output or control frame. Bytes can split
// UTF-8 characters. Resume by counting applied bytes or using ReplayComplete.
type PersistentPTYFrame struct {
	Output         []byte
	ReplayComplete *int64
	Controller     *PersistentPTYControllerChange
	Resized        *PersistentPTYResize
	Exited         *PersistentPTYExit
}

// PersistentPTYConn is a negotiated terminal attachment. Keep a reader active
// to process controller changes. Close detaches and preserves the shell.
type PersistentPTYConn struct {
	socket     *websocket.Conn
	attachment PersistentPTYAttachment
	sendMu     sync.Mutex
	stateMu    sync.Mutex
	size       PTYSize
	generation int64
	controls   bool
	closed     bool
}

// Attachment returns the immutable result of the initial handshake.
func (p *PersistentPTYConn) Attachment() PersistentPTYAttachment { return p.attachment }

// ControlsTerminal reports whether this connection can send input and size frames.
func (p *PersistentPTYConn) ControlsTerminal() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.controls && !p.closed
}

// ConnectPersistentPTY acquires a single-use ticket and negotiates framed input.
func (c *Client) ConnectPersistentPTY(ctx context.Context, id string, opts PersistentPTYAttachOptions) (*PersistentPTYConn, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	if opts.Cursor < 0 || opts.Cursor > 9007199254740991 {
		return nil, errors.New("invalid persistent PTY byte cursor")
	}
	if opts.Role == "" {
		opts.Role = PersistentPTYController
	}
	if !validPersistentPTYRole(opts.Role) || (opts.Role == PersistentPTYObserver && opts.Takeover) {
		return nil, errors.New("invalid persistent PTY role or takeover")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	path := []string{"api", "experimental", "persistent-pty", id}
	request, err := c.request(ctx, http.MethodPost, nil, nil, append(path, "connect-token")...)
	if err != nil {
		return nil, err
	}
	request.Header.Set("X-Opencode-Ticket", "1")
	var token envelope[struct {
		Ticket string `json:"ticket"`
	}]
	if err := c.sendJSON(request, &token, http.StatusOK); err != nil {
		return nil, err
	}
	if token.Data.Ticket == "" {
		return nil, ErrProtocol
	}
	query := url.Values{
		"ticket": {token.Data.Ticket}, "input_protocol": {"1"},
		"cursor": {strconv.FormatInt(opts.Cursor, 10)}, "role": {string(opts.Role)},
	}
	setString(query, "attachment_id", opts.AttachmentID)
	if opts.Takeover {
		query.Set("takeover", "true")
	}
	request, err = c.request(ctx, http.MethodGet, query, nil, append(path, "connect")...)
	if err != nil {
		return nil, err
	}
	if request.URL.Scheme == "https" {
		request.URL.Scheme = "wss"
	} else {
		request.URL.Scheme = "ws"
	}
	// The authenticated ticket request and the ticket-only upgrade stay on c.base.
	socket, response, err := websocket.Dial(ctx, request.URL.String(), &websocket.DialOptions{HTTPClient: &c.stream})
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
		return nil, errors.New("could not connect the OpenCode V2 persistent terminal socket")
	}
	socket.SetReadLimit(4 << 20)
	kind, data, err := socket.Read(ctx)
	if err != nil {
		_ = socket.CloseNow()
		if code := websocket.CloseStatus(err); code != -1 {
			return nil, &PersistentPTYAttachError{Code: code}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("OpenCode V2 persistent terminal closed before attachment")
	}
	var frame struct {
		Type string `json:"type"`
		PersistentPTYAttachment
	}
	a := &frame.PersistentPTYAttachment
	if kind != websocket.MessageText || json.Unmarshal(data, &frame) != nil ||
		frame.Type != "attached" || a.InputProtocol != 1 || a.ID == "" || a.Generation < 0 ||
		!validPersistentPTYRole(a.Role) || !validPersistentPTY(a.Info) || a.Info.ID != id ||
		(opts.Role == PersistentPTYObserver && a.Role != PersistentPTYObserver) ||
		(opts.SessionID != "" && a.Info.SessionID != opts.SessionID) ||
		(opts.AttachmentID != "" && a.ID != opts.AttachmentID) ||
		a.Replay.RequestedOffset != opts.Cursor || a.Replay.AvailableOffset < 0 || a.Replay.EndOffset < a.Replay.AvailableOffset {
		_ = socket.CloseNow()
		return nil, ErrProtocol
	}
	return &PersistentPTYConn{
		socket: socket, attachment: *a, size: a.Info.Size, generation: a.Generation,
		controls: a.Role == PersistentPTYController,
	}, nil
}

func validPersistentPTYRole(role PersistentPTYRole) bool {
	return role == PersistentPTYController || role == PersistentPTYObserver
}

// Read returns the next terminal output or control from a single reader.
func (p *PersistentPTYConn) Read(ctx context.Context) (PersistentPTYFrame, error) {
	for {
		kind, data, err := p.socket.Read(ctx)
		if err != nil {
			_ = p.Close()
			return PersistentPTYFrame{}, err
		}
		if kind == websocket.MessageBinary {
			return PersistentPTYFrame{Output: data}, nil
		}
		frame, err := persistentPTYControl(data)
		if err != nil {
			_ = p.Close()
			return PersistentPTYFrame{}, err
		}
		switch {
		case frame.Controller != nil:
			if !p.applyController(*frame.Controller) {
				continue
			}
		case frame.Exited != nil:
			p.stateMu.Lock()
			p.controls = false
			p.stateMu.Unlock()
		case frame.ReplayComplete == nil && frame.Resized == nil:
			continue
		}
		return frame, nil
	}
}

func (p *PersistentPTYConn) applyController(change PersistentPTYControllerChange) bool {
	p.stateMu.Lock()
	if change.Generation < p.generation {
		p.stateMu.Unlock()
		return false
	}
	p.generation = change.Generation
	controls := change.AttachmentID != nil && *change.AttachmentID == p.attachment.ID
	lostControl := p.controls && !controls
	p.controls = p.controls && controls
	p.stateMu.Unlock()
	if lostControl {
		// A stale input frame can reclaim the server's lease. Abandon the socket
		// and let the caller explicitly reconnect as an observer or take over.
		_ = p.Close()
	}
	return true
}

func persistentPTYControl(data []byte) (PersistentPTYFrame, error) {
	var control struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &control) != nil || control.Type == "" {
		return PersistentPTYFrame{}, ErrProtocol
	}
	switch control.Type {
	case "replay_complete":
		var replay struct {
			Offset *int64 `json:"endOffset"`
		}
		if json.Unmarshal(data, &replay) == nil && replay.Offset != nil && *replay.Offset >= 0 {
			return PersistentPTYFrame{ReplayComplete: replay.Offset}, nil
		}
	case "controller_changed":
		var change PersistentPTYControllerChange
		if json.Unmarshal(data, &change) == nil && change.Generation >= 0 {
			return PersistentPTYFrame{Controller: &change}, nil
		}
	case "resized":
		var resized PersistentPTYResize
		if json.Unmarshal(data, &resized) == nil && validPersistentPTYSize(resized.PTYSize) && resized.Generation >= 0 {
			return PersistentPTYFrame{Resized: &resized}, nil
		}
	case "exited":
		var exit PersistentPTYExit
		if json.Unmarshal(data, &exit) == nil && exit.FinalOffset >= 0 {
			return PersistentPTYFrame{Exited: &exit}, nil
		}
	case "attached":
		// A socket already negotiated its only lease.
	default:
		return PersistentPTYFrame{}, nil
	}
	return PersistentPTYFrame{}, ErrProtocol
}

// Write sends terminal input with the attachment's current viewport size.
func (p *PersistentPTYConn) Write(ctx context.Context, input []byte) error {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	if !p.ControlsTerminal() {
		return ErrPersistentPTYNotController
	}
	return p.writeFrame(ctx, 1, p.size, input)
}

// Resize sends the viewport change using the attached controller lease.
func (p *PersistentPTYConn) Resize(ctx context.Context, size PTYSize) error {
	if !validPersistentPTYSize(size) {
		return errors.New("invalid persistent PTY size")
	}
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	if !p.ControlsTerminal() {
		return ErrPersistentPTYNotController
	}
	if err := p.writeFrame(ctx, 0, size, nil); err != nil {
		return err
	}
	p.size = size
	return nil
}

func (p *PersistentPTYConn) writeFrame(ctx context.Context, kind byte, size PTYSize, input []byte) error {
	// Released V2 input protocol 1 prefixes raw terminal input with type and grid.
	message := make([]byte, 5+len(input))
	message[0] = kind
	binary.BigEndian.PutUint16(message[1:3], uint16(size.Cols))
	binary.BigEndian.PutUint16(message[3:5], uint16(size.Rows))
	copy(message[5:], input)
	return p.socket.Write(ctx, websocket.MessageBinary, message)
}

// Close detaches this lease. Use DeletePersistentPTY to remove the shell.
func (p *PersistentPTYConn) Close() error {
	p.stateMu.Lock()
	if p.closed {
		p.stateMu.Unlock()
		return nil
	}
	p.closed = true
	p.controls = false
	p.stateMu.Unlock()
	return p.socket.CloseNow()
}
