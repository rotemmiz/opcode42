package serverv2

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/rotemmiz/opcode42/internal/session"
)

const (
	browserTunnelPath      = "/api/experimental/browser/tunnel"
	browserTicketHeader    = "X-Opencode-Browser-Ticket"
	browserProtocol        = 1
	browserTicketTTL       = 30 * time.Second
	browserTicketCapacity  = 2048
	browserSocketCapacity  = 512
	browserAttachmentEnded = websocket.StatusCode(4001)
)

var errBrowserTunnel = errors.New("browser tunnel is unavailable")

type browserTunnelPeer interface {
	BrowserDone() <-chan struct{}
	CallBrowser(context.Context, string, any) error
}

type browserAttachment struct {
	SessionID    string `json:"sessionID"`
	ConnectionID string `json:"connectionID"`
	Generation   int64  `json:"generation"`
}

type browserBinding struct {
	owner     browserTunnelPeer
	directory string
	browserAttachment
}

type browserTicket struct {
	browserBinding
	created int64
	slug    string
	expires time.Time
}

type browserTunnel struct {
	writer        sessionWriter
	cors          []string
	reservedPorts []int
	done          chan struct{}

	mu          sync.Mutex
	tickets     map[string]browserTicket
	revoked     map[browserBinding]time.Time
	rejectUntil time.Time
	peers       map[browserTunnelPeer]bool
	sockets     map[string]*browserSocket
}

func newBrowserTunnel(writer sessionWriter, cors []string, port int) *browserTunnel {
	ports := []int{}
	if port > 0 {
		ports = append(ports, port)
	}
	return &browserTunnel{writer: writer, cors: cors, reservedPorts: ports, done: make(chan struct{}),
		tickets: make(map[string]browserTicket), revoked: make(map[browserBinding]time.Time),
		peers: make(map[browserTunnelPeer]bool), sockets: make(map[string]*browserSocket)}
}

// Only this exact upgrade can use a Browser ticket instead of Basic credentials.
func isTicketedBrowserTunnel(r *http.Request) bool {
	header, _ := combinedHeaderValue(r.Header, browserTicketHeader)
	return r.Method == http.MethodGet && r.URL.EscapedPath() == browserTunnelPath && header != "" && validNativePTYUpgrade(r)
}

func (tunnel *browserTunnel) callback(ctx context.Context, directory string, owner browserTunnelPeer,
	method string, raw json.RawMessage,
) (any, error) {
	switch method {
	case "browser.info":
		scope, err := tunnel.writer.config.location(directory)
		if err != nil {
			return nil, err
		}
		return map[string]any{"enabled": experimentalFlag(*scope.entries.Load(), "browser_stream_tunnel"),
			"reservedPorts": tunnel.reservedPorts}, nil
	case "browser.ticket.issue":
		var input struct {
			browserAttachment
			Protocol int `json:"protocol"`
			Location struct {
				Directory   string `json:"directory"`
				WorkspaceID string `json:"workspaceID"`
			} `json:"location"`
		}
		if err := json.Unmarshal(raw, &input); err != nil || input.Protocol != browserProtocol ||
			input.Location.Directory != directory || input.Location.WorkspaceID != "" || !input.valid() {
			return nil, errBrowserTunnel
		}
		return tunnel.issue(ctx, browserBinding{owner, directory, input.browserAttachment})
	case "browser.ticket.revoke":
		var attachment browserAttachment
		if err := json.Unmarshal(raw, &attachment); err != nil || !attachment.valid() {
			return nil, errBrowserTunnel
		}
		tunnel.revoke(browserBinding{owner, directory, attachment})
		return nil, nil
	case "browser.socket.ready", "browser.socket.write", "browser.socket.close":
		return nil, tunnel.socketOperation(ctx, owner, method, raw)
	default:
		return nil, errBrowserTunnel
	}
}

func (attachment browserAttachment) valid() bool {
	return strings.HasPrefix(attachment.SessionID, "ses") && len(attachment.SessionID) <= 2048 &&
		attachment.ConnectionID != "" && len(attachment.ConnectionID) <= 2048 && attachment.Generation > 0
}

func (tunnel *browserTunnel) issue(ctx context.Context, binding browserBinding) (any, error) {
	unlock := tunnel.writer.lockMutations()
	defer unlock()
	row, err := tunnel.writer.sessions.GetV2(ctx, binding.SessionID)
	if err != nil || !tunnel.ownsLocation(row, binding.directory) {
		return nil, errBrowserTunnel
	}
	var entropy [32]byte
	_, _ = rand.Read(entropy[:])
	token := base64.RawURLEncoding.EncodeToString(entropy[:])
	tunnel.mu.Lock()
	defer tunnel.mu.Unlock()
	now := time.Now()
	tunnel.purge(now)
	if ctx.Err() != nil || !tunnel.accepts(binding.owner) || now.Before(tunnel.rejectUntil) || now.Before(tunnel.revoked[binding]) ||
		len(tunnel.tickets) >= browserTicketCapacity {
		return nil, errBrowserTunnel
	}
	tunnel.trackPeer(binding.owner)
	tunnel.tickets[token] = browserTicket{binding, row.Time.Created, row.Slug, now.Add(browserTicketTTL)}
	return map[string]any{"ticket": token, "expiresIn": int(browserTicketTTL / time.Second),
		"protocol": browserProtocol, "path": browserTunnelPath}, nil
}

func (tunnel *browserTunnel) ownsLocation(row session.ReadRow, directory string) bool {
	return resolveLocationPath(tunnel.writer.cwd, row.Directory) == directory
}

func (tunnel *browserTunnel) accepts(owner browserTunnelPeer) bool {
	peerDone := owner.BrowserDone()
	if peerDone == nil {
		return false
	}
	select {
	case <-tunnel.done:
		return false
	case <-peerDone:
		return false
	default:
		return true
	}
}

func (tunnel *browserTunnel) trackPeer(owner browserTunnelPeer) {
	if tunnel.peers[owner] {
		return
	}
	tunnel.peers[owner] = true
	go func() {
		select {
		case <-tunnel.done:
		case <-owner.BrowserDone():
		}
		tunnel.mu.Lock()
		defer tunnel.mu.Unlock()
		delete(tunnel.peers, owner)
		tunnel.revokeWhere(func(binding browserBinding) bool { return binding.owner == owner },
			websocket.StatusServiceRestart, "worker stopped")
	}()
}

func (tunnel *browserTunnel) purge(now time.Time) {
	for token, ticket := range tunnel.tickets {
		if !now.Before(ticket.expires) {
			delete(tunnel.tickets, token)
		}
	}
	for binding, until := range tunnel.revoked {
		if !now.Before(until) {
			delete(tunnel.revoked, binding)
		}
	}
}

func (tunnel *browserTunnel) revoke(binding browserBinding) {
	tunnel.mu.Lock()
	defer tunnel.mu.Unlock()
	now := time.Now()
	tunnel.purge(now)
	// Retain the revoked generation for the lifetime of racing ticket calls.
	if len(tunnel.revoked) < browserTicketCapacity {
		tunnel.revoked[binding] = now.Add(browserTicketTTL)
	} else {
		tunnel.rejectUntil = now.Add(browserTicketTTL)
	}
	for token, ticket := range tunnel.tickets {
		if ticket.browserBinding == binding {
			delete(tunnel.tickets, token)
		}
	}
	for _, socket := range tunnel.sockets {
		if socket.browserBinding == binding {
			socket.revoke()
		}
	}
}

func (tunnel *browserTunnel) revokeWhere(matches func(browserBinding) bool, code websocket.StatusCode, reason string) {
	for token, ticket := range tunnel.tickets {
		if matches(ticket.browserBinding) {
			delete(tunnel.tickets, token)
		}
	}
	for _, socket := range tunnel.sockets {
		if matches(socket.browserBinding) {
			socket.close(code, reason)
		}
	}
}

func (tunnel *browserTunnel) revokeSession(sessionID string) {
	tunnel.mu.Lock()
	defer tunnel.mu.Unlock()
	tunnel.revokeWhere(func(binding browserBinding) bool { return binding.SessionID == sessionID },
		browserAttachmentEnded, "closed")
}

func (tunnel *browserTunnel) revokeLocation(directory string) {
	tunnel.mu.Lock()
	defer tunnel.mu.Unlock()
	tunnel.revokeWhere(func(binding browserBinding) bool { return binding.directory == directory },
		websocket.StatusServiceRestart, "location shut down")
}

func (tunnel *browserTunnel) close() {
	tunnel.mu.Lock()
	defer tunnel.mu.Unlock()
	select {
	case <-tunnel.done:
		return
	default:
		close(tunnel.done)
	}
	tunnel.revokeWhere(func(browserBinding) bool { return true }, websocket.StatusServiceRestart, "server stopping")
}

func browserUpgradeField(r *http.Request, header, query string) string {
	if values := r.Header.Values(header); len(values) != 0 {
		if len(values) != 1 {
			return ""
		}
		return strings.TrimSpace(values[0])
	}
	value, reason := queryString(r.URL.RawQuery, query)
	if value == nil || reason != "" {
		return ""
	}
	return strings.TrimSpace(*value)
}

func (tunnel *browserTunnel) connect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.EscapedPath() != browserTunnelPath {
		notFound(w, r)
		return
	}
	if len(r.Header.Values("Origin")) > 1 || !nativePTYOriginAllowed(r, tunnel.cors) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !validNativePTYUpgrade(r) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, key := range []string{"ticket", "location[workspace]", "location[workspaceID]"} {
		for range formValues(r.URL.RawQuery, key) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	if !validLocationQuery(w, r) {
		return
	}
	if _, reason := queryString(r.URL.RawQuery, "location[directory]"); reason != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ticket := browserUpgradeField(r, browserTicketHeader, "ticket")
	sessionID := browserUpgradeField(r, "X-Opencode-Browser-Session", "sessionID")
	connectionID := browserUpgradeField(r, "X-Opencode-Browser-Connection", "connectionID")
	protocol := browserUpgradeField(r, "X-Opencode-Browser-Protocol", "protocol")
	directory := resolveLocationPath(tunnel.writer.cwd, requestDirectory(r, tunnel.writer.cwd))
	if ticket == "" || protocol != strconv.Itoa(browserProtocol) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	socket := tunnel.claim(r.Context(), ticket, sessionID, connectionID, directory)
	if socket == nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	defer tunnel.removeSocket(socket)
	if socket.ctx.Err() != nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err == nil {
		socket.serve(conn, ticket)
	}
}

func (tunnel *browserTunnel) claim(ctx context.Context, token, sessionID, connectionID, directory string) *browserSocket {
	// An unauthenticated upgrade must not create a location gate. Acquire it
	// only after matching a ticket, and look the ticket up again under the lock.
	tunnel.mu.Lock()
	entry, found := tunnel.tickets[token]
	matched := found && entry.SessionID == sessionID && entry.ConnectionID == connectionID && entry.directory == directory
	tunnel.mu.Unlock()
	if !matched {
		return nil
	}
	// Keep the location stable until the socket is visible to its eviction path.
	holdLocation(ctx, directory)
	defer releaseLocation(ctx)
	unlock := tunnel.writer.lockMutations()
	defer unlock()
	row, err := tunnel.writer.sessions.GetV2(ctx, sessionID)
	tunnel.mu.Lock()
	defer tunnel.mu.Unlock()
	ticket, found := tunnel.tickets[token]
	if !found || ticket.SessionID != sessionID || ticket.ConnectionID != connectionID || ticket.directory != directory ||
		!tunnel.accepts(ticket.owner) || len(tunnel.sockets) >= browserSocketCapacity {
		return nil
	}
	if !time.Now().Before(ticket.expires) {
		delete(tunnel.tickets, token)
		return nil
	}
	if err != nil || row.Time.Created != ticket.created || row.Slug != ticket.slug || !tunnel.ownsLocation(row, directory) {
		delete(tunnel.tickets, token)
		return nil
	}
	delete(tunnel.tickets, token)
	socket := newBrowserSocket(ctx, ticket.browserBinding)
	tunnel.sockets[socket.id] = socket
	return socket
}

func (tunnel *browserTunnel) removeSocket(socket *browserSocket) {
	socket.stop()
	tunnel.mu.Lock()
	defer tunnel.mu.Unlock()
	delete(tunnel.sockets, socket.id)
}
