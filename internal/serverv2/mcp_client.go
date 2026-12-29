package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"time"

	"github.com/coder/websocket"
	mcpgo "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

const clientMCPPath = "/api/experimental/client-mcp"

var clientMCPName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type clientMCPRoutes struct {
	runtime *nativeMCP
	tickets *nativePTYTickets
	cors    []string
}

func (routes clientMCPRoutes) token(w http.ResponseWriter, r *http.Request) {
	name, ok := readClientMCPName(w, r)
	if !ok {
		return
	}
	location, _, ok := routes.runtime.location(w, r)
	if !ok {
		return
	}
	header, _ := combinedHeaderValue(r.Header, "X-Opencode-Ticket")
	if header != "1" || !nativePTYOriginAllowed(r, routes.cors) {
		writeJSON(w, http.StatusForbidden, apiError{Tag: "ForbiddenError", Message: "Invalid client MCP connect token request"})
		return
	}
	token, err := routes.tickets.issue(nativePTYTicketScope{mcpClient: name, directory: location.Directory})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, scopedCatalog{Location: location, Data: token})
}

func (routes clientMCPRoutes) connect(w http.ResponseWriter, r *http.Request) {
	name, ok := readClientMCPName(w, r)
	if !ok || !validLocationQuery(w, r) {
		return
	}
	if !nativePTYOriginAllowed(r, routes.cors) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ticket, reason := queryString(r.URL.RawQuery, "ticket")
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "ticket", reason))
		return
	}
	directory := normalizeRequestedDirectory(requestDirectory(r, routes.runtime.cwd))
	if ticket != nil && *ticket != "" &&
		!routes.tickets.consume(*ticket, nativePTYTicketScope{mcpClient: name, directory: directory}) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !validNativePTYUpgrade(r) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_, absolute, ok := nativeWorkspaceLocation(w, r, routes.runtime.cwd)
	if !ok {
		return
	}
	scope, err := routes.runtime.scope(absolute)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if !routes.runtime.trackWork(absolute, scope) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer scope.work.Done()
	releaseLocation(r.Context())

	socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer func() { _ = socket.CloseNow() }()
	socket.SetReadLimit(64 << 20)

	wire := &clientMCPWire{socket: socket, ended: make(chan struct{})}
	root := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
	client := mcpgo.NewClient(transport.NewIO(wire, wire, nil), mcpgo.WithRootsHandler(clientMCPRoot(root.String())))
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithCancel(scope.ctx)
	defer cancel()

	detach, err := scope.manager.Attach(ctx, name, client)
	if err != nil {
		if scope.ctx.Err() != nil {
			_ = socket.Close(websocket.StatusServiceRestart, "location shut down")
		} else {
			_ = socket.Close(websocket.StatusInternalError, "attach failed")
		}
		return
	}
	defer detach()

	select {
	case <-wire.ended:
	case <-scope.ctx.Done():
		_ = socket.Close(websocket.StatusServiceRestart, "location shut down")
	}
}

func readClientMCPName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name, reason := queryString(r.URL.RawQuery, "name")
	if reason == "" {
		switch {
		case name == nil:
			reason = "Missing key"
		case !clientMCPName.MatchString(*name):
			reason = "Invalid MCP client name"
		default:
			return *name, true
		}
	}
	writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "name", reason))
	return "", false
}

func isTicketedClientMCPConnect(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.EscapedPath() == clientMCPPath &&
		singlePTYSearchParam(r.URL.RawQuery, "ticket") != ""
}

type clientMCPRoot string

func (root clientMCPRoot) ListRoots(context.Context, mcp.ListRootsRequest) (*mcp.ListRootsResult, error) {
	return &mcp.ListRootsResult{Roots: []mcp.Root{{URI: string(root)}}}, nil
}

// The MCP library manages line-delimited JSON-RPC streams. The adapter
// preserves one message per WebSocket frame, including pretty-printed input.
type clientMCPWire struct {
	socket *websocket.Conn
	ended  chan struct{}
	frame  bytes.Buffer
}

func (wire *clientMCPWire) Read(p []byte) (int, error) {
	for wire.frame.Len() == 0 {
		_, data, err := wire.socket.Read(context.Background())
		if err != nil {
			close(wire.ended)
			return 0, io.EOF
		}
		if err := json.Compact(&wire.frame, data); err != nil {
			continue
		}
		_ = wire.frame.WriteByte('\n')
	}
	return wire.frame.Read(p)
}

func (wire *clientMCPWire) Write(p []byte) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := wire.socket.Write(ctx, websocket.MessageText, bytes.TrimSuffix(p, []byte{'\n'})); err != nil {
		return 0, err
	}
	return len(p), nil
}

// The HTTP handler selects the close code and closes the socket.
func (wire *clientMCPWire) Close() error { return nil }
