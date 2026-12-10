package serverv2

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/rotemmiz/opcode42/internal/pty"
	"github.com/rotemmiz/opcode42/internal/ptyhelper"
)

const (
	persistentPTYController  = "controller"
	persistentPTYObserver    = "observer"
	persistentPTYUnavailable = websocket.StatusCode(4404)
)

type persistentPTYSubscribeReply struct {
	Type            string             `json:"type"`
	Process         ptyhelper.Terminal `json:"process"`
	Role            string             `json:"role"`
	Generation      int64              `json:"generation"`
	RequestedOffset int64              `json:"requested_offset"`
	AvailableOffset int64              `json:"available_offset"`
	EndOffset       int64              `json:"end_offset"`
	Truncated       bool               `json:"truncated"`
	Replay          []byte             `json:"replay_base64"`
}

type persistentPTYReplay struct {
	RequestedOffset int64 `json:"requestedOffset"`
	AvailableOffset int64 `json:"availableOffset"`
	EndOffset       int64 `json:"endOffset"`
	Truncated       bool  `json:"truncated"`
}

type persistentPTYAttachmentOptions struct {
	id       string
	cursor   int64
	role     string
	framed   bool
	takeover bool
}

func (routes *persistentPTYRoutes) connectToken(w http.ResponseWriter, r *http.Request) {
	id, ok := nativePTYPathID(w, r)
	if !ok {
		return
	}
	header, _ := combinedHeaderValue(r.Header, "X-Opencode-Ticket")
	if header != "1" || !nativePTYOriginAllowed(r, routes.cors) {
		writeJSON(w, http.StatusForbidden, apiError{Tag: "ForbiddenError", Message: "Invalid persistent PTY connect token request"})
		return
	}
	if _, _, err := routes.resolve(r.Context(), id); err != nil {
		writePersistentPTYError(w, id, err)
		return
	}
	token, err := routes.tickets.issue(nativePTYTicketScope{ptyID: id})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Data nativePTYToken `json:"data"`
	}{token})
}

func (routes *persistentPTYRoutes) connect(w http.ResponseWriter, r *http.Request) {
	id, ok := nativePTYPathID(w, r)
	if !ok {
		return
	}
	if !nativePTYOriginAllowed(r, routes.cors) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	query := r.URL.RawQuery
	if ticket := singlePTYSearchParam(query, "ticket"); ticket != "" &&
		!routes.tickets.consume(ticket, nativePTYTicketScope{ptyID: id}) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	cursor, valid := parseQueryInteger(singlePTYSearchParam(query, "cursor"))
	if !valid || cursor < 0 || !validNativePTYUpgrade(r) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	attachmentID := singlePTYSearchParam(query, "attachment_id")
	if attachmentID == "" {
		attachmentID = uuid.NewString()
	}
	options := persistentPTYAttachmentOptions{
		id: attachmentID, cursor: cursor, role: persistentPTYController,
		framed:   singlePTYSearchParam(query, "input_protocol") == "1",
		takeover: singlePTYSearchParam(query, "takeover") == "true",
	}
	if singlePTYSearchParam(query, "role") == persistentPTYObserver {
		options.role = persistentPTYObserver
	}

	// The native PTY Origin policy above also accepts same-host and configured peers.
	socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer func() { _ = socket.CloseNow() }()
	socket.SetReadLimit(4 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if routes.stopping != nil {
		go func() {
			select {
			case <-routes.stopping:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	// The released server upgrades before looking up the terminal or attaching.
	// Missing terminals and rejected leases are reported by the same close frame.
	client, terminal, err := routes.resolve(ctx, id)
	if err != nil || client == nil || terminal == nil {
		if ctx.Err() == nil {
			_ = socket.Close(persistentPTYUnavailable, "terminal unavailable")
		}
		return
	}
	var attached persistentPTYSubscribeReply
	stream, err := client.Open(ctx, map[string]any{
		"op": "subscribe", "id": terminal.ID, "offset": options.cursor,
		"attachment_id": options.id, "role": options.role, "takeover": options.takeover,
	}, &attached)
	if err != nil {
		if ctx.Err() == nil {
			_ = socket.Close(persistentPTYUnavailable, "terminal unavailable")
		}
		return
	}
	defer func() { _ = stream.Close() }()
	if attached.Type != "attached" || attached.Process.ID != terminal.ID || attached.Process.PTY == nil ||
		(attached.Role != persistentPTYController && attached.Role != persistentPTYObserver) {
		_ = socket.Close(persistentPTYUnavailable, "terminal unavailable")
		return
	}
	if attached.Role == persistentPTYController {
		routes.selectTerminal(attached.Process.Group, terminal.ID)
	}
	if !sendPersistentPTYReplay(ctx, socket, options, attached) {
		return
	}
	go func() {
		defer cancel()
		routes.readPersistentPTYInput(ctx, socket, client, attached.Process, options)
	}()
	routes.relayPersistentPTY(ctx, socket, stream, client, attached.Process)
}

func sendPersistentPTYReplay(ctx context.Context, socket *websocket.Conn, options persistentPTYAttachmentOptions, attached persistentPTYSubscribeReply) bool {
	protocol := 0
	if options.framed {
		protocol = 1
	}
	opening := struct {
		Type          string                `json:"type"`
		AttachmentID  string                `json:"attachmentID"`
		InputProtocol int                   `json:"inputProtocol"`
		Info          persistentPTYWireInfo `json:"info"`
		Role          string                `json:"role"`
		Generation    int64                 `json:"generation"`
		Replay        persistentPTYReplay   `json:"replay"`
	}{
		Type: "attached", AttachmentID: options.id, InputProtocol: protocol,
		Info: persistentPTYInfo(attached.Process), Role: attached.Role, Generation: attached.Generation,
		Replay: persistentPTYReplay{attached.RequestedOffset, attached.AvailableOffset, attached.EndOffset, attached.Truncated},
	}
	if !writePersistentPTYJSON(ctx, socket, opening) {
		return false
	}
	if len(attached.Replay) != 0 && !writeNativePTYFrame(ctx, socket, pty.Frame{Binary: true, Data: attached.Replay}) {
		return false
	}
	return writePersistentPTYJSON(ctx, socket, struct {
		Type      string `json:"type"`
		EndOffset int64  `json:"endOffset"`
	}{"replay_complete", attached.EndOffset})
}

func writePersistentPTYJSON(ctx context.Context, socket *websocket.Conn, value any) bool {
	body, err := json.Marshal(value)
	return err == nil && writeNativePTYFrame(ctx, socket, pty.Frame{Data: body})
}

func (routes *persistentPTYRoutes) readPersistentPTYInput(ctx context.Context, socket *websocket.Conn, client *ptyhelper.Client, terminal ptyhelper.Terminal, options persistentPTYAttachmentOptions) {
	for {
		_, data, err := socket.Read(ctx)
		if err != nil {
			return
		}
		operation, cols, rows, input, ok := decodePersistentPTYInput(data, options.framed, terminal.PTY.Cols, terminal.PTY.Rows)
		if !ok {
			continue
		}
		fields := map[string]any{"attachment_id": options.id, "cols": cols, "rows": rows}
		if operation == "input" {
			fields["data_base64"] = base64.StdEncoding.EncodeToString(input)
		}
		// Submit input and control on one-shot helper connections. The helper
		// owns the lease and can reject an old or ineligible attachment.
		if err := client.TerminalCommand(ctx, operation, terminal.ID, fields); err == nil {
			routes.selectTerminal(terminal.Group, terminal.ID)
		}
	}
}

func decodePersistentPTYInput(frame []byte, framed bool, cols, rows int) (operation string, width, height int, input []byte, ok bool) {
	if !framed {
		return "input", cols, rows, frame, true
	}
	if len(frame) < 5 || frame[0] > 1 {
		return "", 0, 0, nil, false
	}
	width = int(binary.BigEndian.Uint16(frame[1:3]))
	height = int(binary.BigEndian.Uint16(frame[3:5]))
	if width == 0 || height == 0 {
		return "", 0, 0, nil, false
	}
	if frame[0] == 0 {
		return "control", width, height, nil, true
	}
	return "input", width, height, frame[5:], true
}

func (routes *persistentPTYRoutes) relayPersistentPTY(ctx context.Context, socket *websocket.Conn, stream *ptyhelper.Conn, client *ptyhelper.Client, terminal ptyhelper.Terminal) {
	for {
		raw, err := stream.Read(ctx)
		if err != nil {
			break
		}
		frame, exited, err := decodePersistentPTYFrame(raw)
		if err != nil {
			break
		}
		if exited {
			// Bind cleanup to this subscription's helper when terminal IDs can
			// be reused by a replacement. Closing the browser cannot cancel it.
			go routes.removeExitedPersistentPTY(ctx, client, terminal)
		}
		if len(frame.Data) != 0 && !writeNativePTYFrame(ctx, socket, frame) {
			return
		}
		if exited {
			break
		}
	}
	if ctx.Err() == nil {
		_ = socket.Close(websocket.StatusNormalClosure, "")
	}
}

func (routes *persistentPTYRoutes) removeExitedPersistentPTY(ctx context.Context, client *ptyhelper.Client, terminal ptyhelper.Terminal) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = routes.removePersistentPTY(cleanup, client, terminal)
}

func decodePersistentPTYFrame(raw []byte) (pty.Frame, bool, error) {
	if len(raw) == 0 {
		return pty.Frame{}, false, errors.New("empty persistent PTY helper frame")
	}
	if raw[0] == 0 {
		// Protocol 9 prefixes terminal bytes with the kind and two uint64 offsets.
		if len(raw) < 17 {
			return pty.Frame{}, false, errors.New("short persistent PTY helper output frame")
		}
		return pty.Frame{Binary: true, Data: raw[17:]}, false, nil
	}
	var wire struct {
		Type         string  `json:"type"`
		Cols         int     `json:"cols"`
		Rows         int     `json:"rows"`
		Generation   int64   `json:"generation"`
		Checkpoint   []byte  `json:"checkpoint_base64"`
		AttachmentID *string `json:"attachment_id"`
		ExitCode     *int    `json:"exit_code"`
		FinalOffset  int64   `json:"final_offset"`
		Title        string  `json:"title"`
		Process      *string `json:"process"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return pty.Frame{}, false, err
	}
	var public any
	switch wire.Type {
	case "resized":
		public = struct {
			Type       string `json:"type"`
			Cols       int    `json:"cols"`
			Rows       int    `json:"rows"`
			Generation int64  `json:"generation"`
			Checkpoint string `json:"checkpoint"`
		}{wire.Type, wire.Cols, wire.Rows, wire.Generation, base64.StdEncoding.EncodeToString(wire.Checkpoint)}
	case "controller_changed":
		public = struct {
			Type         string  `json:"type"`
			AttachmentID *string `json:"attachmentID,omitempty"`
			Generation   int64   `json:"generation"`
		}{wire.Type, wire.AttachmentID, wire.Generation}
	case "exited":
		public = struct {
			Type        string `json:"type"`
			ExitCode    *int   `json:"exitCode,omitempty"`
			FinalOffset int64  `json:"finalOffset"`
		}{wire.Type, wire.ExitCode, wire.FinalOffset}
	case "title_changed":
		public = struct {
			Type  string `json:"type"`
			Title string `json:"title"`
		}{wire.Type, wire.Title}
	case "foreground_process_changed":
		public = struct {
			Type    string  `json:"type"`
			Process *string `json:"process"`
		}{wire.Type, wire.Process}
	default:
		return pty.Frame{}, false, nil
	}
	body, err := json.Marshal(public)
	return pty.Frame{Data: body}, wire.Type == "exited", err
}

func isTicketedPersistentPTYConnect(r *http.Request) bool {
	if r.Method != http.MethodGet || singlePTYSearchParam(r.URL.RawQuery, "ticket") == "" {
		return false
	}
	path := strings.TrimRight(r.URL.EscapedPath(), "/")
	rest, ok := strings.CutPrefix(path, "/api/experimental/persistent-pty/")
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(rest, "/connect")
	return ok && id != "" && !strings.ContainsRune(id, '/')
}
