package serverv2

import (
	"bytes"
	"container/list"
	"context"
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	whatwgurl "github.com/nlnwa/whatwg-url/url"

	"github.com/rotemmiz/opcode42/internal/pty"
)

const (
	nativePTYTicketLifetime = 60 * time.Second
	nativePTYTicketCapacity = 10000
	nativePTYWriteTimeout   = 30 * time.Second
)

type nativePTYTicketScope struct {
	ptyID     string
	mcpClient string
	directory string
}

type nativePTYToken struct {
	Ticket    string `json:"ticket"`
	ExpiresIn int    `json:"expires_in"`
}

type nativePTYTicket struct {
	nativePTYTicketScope
	value   string
	expires time.Time
}

// A ticket authorizes one upgrade to one target and one lexical location. The
// store is local to one V2 listener and discards stale or capacity-evicted tickets.
type nativePTYTickets struct {
	mu      sync.Mutex
	byValue map[string]*list.Element
	issued  list.List
}

func newNativePTYTickets() *nativePTYTickets {
	return &nativePTYTickets{byValue: make(map[string]*list.Element)}
}

func (tickets *nativePTYTickets) issue(scope nativePTYTicketScope) (nativePTYToken, error) {
	random, err := uuid.NewRandom()
	if err != nil {
		return nativePTYToken{}, err
	}
	value := random.String()
	tickets.mu.Lock()
	defer tickets.mu.Unlock()
	now := time.Now()
	tickets.purge(now)
	if len(tickets.byValue) == nativePTYTicketCapacity {
		tickets.remove(tickets.issued.Front())
	}
	entry := nativePTYTicket{nativePTYTicketScope: scope, value: value, expires: now.Add(nativePTYTicketLifetime)}
	tickets.byValue[value] = tickets.issued.PushBack(entry)
	return nativePTYToken{Ticket: value, ExpiresIn: int(nativePTYTicketLifetime / time.Second)}, nil
}

func (tickets *nativePTYTickets) consume(value string, scope nativePTYTicketScope) bool {
	tickets.mu.Lock()
	defer tickets.mu.Unlock()
	tickets.purge(time.Now())
	entry := tickets.byValue[value]
	if entry == nil || entry.Value.(nativePTYTicket).nativePTYTicketScope != scope {
		return false
	}
	tickets.remove(entry)
	return true
}

func (tickets *nativePTYTickets) purge(now time.Time) {
	for entry := tickets.issued.Front(); entry != nil && !now.Before(entry.Value.(nativePTYTicket).expires); entry = tickets.issued.Front() {
		tickets.remove(entry)
	}
}

func (tickets *nativePTYTickets) remove(entry *list.Element) {
	delete(tickets.byValue, entry.Value.(nativePTYTicket).value)
	tickets.issued.Remove(entry)
}

func (routes *ptyRoutes) connectToken(w http.ResponseWriter, r *http.Request) {
	manager, scope, ptyID, ok := routes.target(w, r)
	if !ok {
		return
	}
	header, _ := combinedHeaderValue(r.Header, "X-Opencode-Ticket")
	if header != "1" || !nativePTYOriginAllowed(r, routes.cors) {
		writeJSON(w, http.StatusForbidden, apiError{Tag: "ForbiddenError", Message: "Invalid PTY connect token request"})
		return
	}
	if _, err := manager.Get(ptyID); err != nil {
		if errors.Is(err, pty.ErrNotFound) {
			writeNativePTYNotFound(w, ptyID)
		} else {
			writeUnexpected(w, r, err)
		}
		return
	}
	token, err := routes.tickets.issue(nativePTYTicketScope{ptyID: ptyID, directory: scope.Directory})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Location sessionLocation `json:"location"`
		Data     nativePTYToken  `json:"data"`
	}{Location: scope, Data: token})
}

func (routes *ptyRoutes) connect(w http.ResponseWriter, r *http.Request) {
	ptyID, ok := nativePTYPathID(w, r)
	if !ok {
		return
	}
	if !nativePTYOriginAllowed(r, routes.cors) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if ticket := singlePTYSearchParam(r.URL.RawQuery, "ticket"); ticket != "" &&
		!routes.tickets.consume(ticket, nativePTYTicketScope{ptyID: ptyID, directory: routes.locationDirectory(r)}) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	manager, _, _, ok := routes.target(w, r)
	if !ok {
		return
	}
	if _, err := manager.Get(ptyID); err != nil {
		if errors.Is(err, pty.ErrNotFound) {
			w.WriteHeader(http.StatusNotFound)
		} else {
			writeUnexpected(w, r, err)
		}
		return
	}
	if !validNativePTYUpgrade(r) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// The connection retains this manager. Eviction can close it while the
	// socket is attached, so release the request's location lock before upgrade.
	releaseLocation(r.Context())

	// The V2 Origin policy above accepts same-host and configured web clients.
	// Skip the library's redundant check, which would exclude those peers.
	connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer func() { _ = connection.CloseNow() }()
	connection.SetReadLimit(4 << 20)

	frames, attachment, err := manager.Connect(ptyID, nativePTYCursor(r.URL.RawQuery))
	if err != nil {
		reason := "session not found"
		if errors.Is(err, pty.ErrExited) {
			reason = "session exited"
		}
		_ = connection.Close(websocket.StatusCode(4404), reason)
		return
	}
	defer attachment.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		defer cancel()
		for {
			kind, data, err := connection.Read(ctx)
			if err != nil {
				return
			}
			if kind == websocket.MessageBinary {
				data = bytes.TrimPrefix(data, []byte("\ufeff"))
			}
			if utf8.Valid(data) {
				attachment.Write(data)
			}
		}
	}()

	for _, frame := range frames {
		if !writeNativePTYFrame(ctx, connection, frame) {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-routes.stopping:
			_ = connection.Close(websocket.StatusServiceRestart, "location shut down")
			return
		case frame, ok := <-attachment.Live():
			if !ok {
				select {
				case <-routes.stopping:
					_ = connection.Close(websocket.StatusServiceRestart, "location shut down")
				default:
					_ = connection.Close(websocket.StatusNormalClosure, "")
				}
				return
			}
			if !writeNativePTYFrame(ctx, connection, frame) {
				return
			}
		}
	}
}

func writeNativePTYFrame(ctx context.Context, socket *websocket.Conn, frame pty.Frame) bool {
	typeCode := websocket.MessageText
	if frame.Binary {
		typeCode = websocket.MessageBinary
	}
	writeCtx, cancel := context.WithTimeout(ctx, nativePTYWriteTimeout)
	defer cancel()
	return socket.Write(writeCtx, typeCode, frame.Data) == nil
}

func nativePTYPathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	ptyID, err := url.PathUnescape(chi.URLParam(r, "ptyID"))
	if err != nil || !utf8.ValidString(ptyID) {
		notFound(w, r)
		return "", false
	}
	if !strings.HasPrefix(ptyID, "pty") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "ptyID", `Expected a string starting with "pty"`))
		return "", false
	}
	return ptyID, true
}

func nativePTYOriginAllowed(r *http.Request, configured []string) bool {
	origin, _ := combinedHeaderValue(r.Header, "Origin")
	if isAllowedCORSOrigin(origin, configured) {
		return true
	}
	u, err := whatwgurl.Parse(origin)
	return err == nil && r.Host != "" && u.Host() == r.Host
}

func validNativePTYUpgrade(r *http.Request) bool {
	upgrade, _ := combinedHeaderValue(r.Header, "Upgrade")
	protocol, _ := combinedHeaderValue(r.Header, "Sec-WebSocket-Version")
	key, _ := combinedHeaderValue(r.Header, "Sec-WebSocket-Key")
	if !strings.EqualFold(upgrade, "websocket") || protocol != "13" || !r.ProtoAtLeast(1, 1) {
		return false
	}
	if decoded, err := base64.StdEncoding.DecodeString(key); err != nil || len(decoded) != 16 {
		return false
	}
	connection, _ := combinedHeaderValue(r.Header, "Connection")
	for token := range strings.SplitSeq(connection, ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}

func singlePTYSearchParam(query, key string) string {
	var found bool
	var result string
	for value := range formValues(query, key) {
		if found {
			return ""
		}
		found, result = true, value
	}
	return result
}

func nativePTYCursor(query string) int {
	value, ok := parseQueryInteger(singlePTYSearchParam(query, "cursor"))
	if !ok || value < -1 {
		return 0
	}
	return int(min(value, int64(math.MaxInt)))
}

// The outer authorizer waives Basic credentials only for the one selected
// connect handler that atomically validates this ticket. Use the same escaped
// path shape as the V2 router and the same single-valued query parsing.
func isTicketedNativePTYConnect(r *http.Request) bool {
	if r.Method != http.MethodGet || singlePTYSearchParam(r.URL.RawQuery, "ticket") == "" {
		return false
	}
	path := strings.TrimRight(r.URL.EscapedPath(), "/")
	rest, ok := strings.CutPrefix(path, "/api/pty/")
	if !ok {
		return false
	}
	ptyID, ok := strings.CutSuffix(rest, "/connect")
	return ok && ptyID != "" && !strings.ContainsRune(ptyID, '/')
}
