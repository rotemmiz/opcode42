package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/rotemmiz/opcode42/internal/auth"
)

func TestNativePTYTicketScopeAndLifetime(t *testing.T) {
	tickets := newNativePTYTickets()
	scope := nativePTYTicketScope{ptyID: "pty_1", directory: "/location"}
	issued, err := tickets.issue(scope)
	if err != nil {
		t.Fatal(err)
	}
	id, err := uuid.Parse(issued.Ticket)
	if err != nil || id.Version() != 4 || issued.ExpiresIn != 60 {
		t.Fatalf("ticket = %#v, id = %s, error = %v", issued, id, err)
	}
	for _, wrong := range []nativePTYTicketScope{
		{ptyID: "pty_other", directory: scope.directory},
		{ptyID: scope.ptyID, directory: "/other"},
		{mcpClient: scope.ptyID, directory: scope.directory},
	} {
		if tickets.consume(issued.Ticket, wrong) {
			t.Fatalf("ticket authorized unrelated scope %#v", wrong)
		}
	}
	var workers sync.WaitGroup
	var winners atomic.Int32
	for range 16 {
		workers.Go(func() {
			if tickets.consume(issued.Ticket, scope) {
				winners.Add(1)
			}
		})
	}
	workers.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("%d concurrent consumers used a single-use ticket", got)
	}
	expired, err := tickets.issue(scope)
	if err != nil {
		t.Fatal(err)
	}
	entry := tickets.byValue[expired.Ticket]
	value := entry.Value.(nativePTYTicket)
	value.expires = time.Now().Add(-time.Second)
	entry.Value = value
	if tickets.consume(expired.Ticket, scope) {
		t.Fatal("expired ticket authorized an upgrade")
	}
}

func TestNativePTYTicketCapacityAndOrigin(t *testing.T) {
	tickets := newNativePTYTickets()
	scope := nativePTYTicketScope{ptyID: "pty_1", directory: "/location"}
	oldest, err := tickets.issue(scope)
	if err != nil {
		t.Fatal(err)
	}
	var latest nativePTYToken
	for range nativePTYTicketCapacity {
		latest, err = tickets.issue(scope)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(tickets.byValue) != nativePTYTicketCapacity || tickets.consume(oldest.Ticket, scope) || !tickets.consume(latest.Ticket, scope) {
		t.Fatal("ticket capacity did not evict only the oldest entry")
	}
	for _, tc := range []struct {
		origin  string
		allowed bool
	}{
		{"", true}, {"https://dashboard.invalid:8443", true}, {"http://dashboard.invalid:8443", true},
		{"https://dashboard.invalid:8444", false}, {"https://configured.invalid", true}, {"https://foreign.invalid", false},
	} {
		request := httptest.NewRequest(http.MethodGet, "https://dashboard.invalid:8443/api/pty/pty_1/connect", nil)
		request.Header.Set("Origin", tc.origin)
		if got := nativePTYOriginAllowed(request, []string{"https://configured.invalid"}); got != tc.allowed {
			t.Errorf("origin %q allowed = %v, want %v", tc.origin, got, tc.allowed)
		}
	}
}

func TestNativePTYTicketAuthorizationBoundary(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		bypass         bool
	}{
		{http.MethodGet, "/api/pty/pty_1/connect?ticket=one", true},
		{http.MethodGet, "/api/pty/pty_1/connect/?ticket=one", true},
		{http.MethodGet, "/api/pty/pty_1/connect?ticket=", false},
		{http.MethodGet, "/api/pty/pty_1/connect?ticket=one&ticket=two", false},
		{http.MethodGet, "/api/pty/pty_1/connect?ticket=one&t%69cket=two", false},
		{http.MethodGet, "/api/pty/pty_1/connect-token?ticket=one", false},
		{http.MethodGet, "/api/pty/pty_1/sibling/connect?ticket=one", false},
		{http.MethodGet, "/api/session?ticket=one", false},
		{http.MethodPost, "/api/pty/pty_1/connect?ticket=one", false},
		{http.MethodHead, "/api/pty/pty_1/connect?ticket=one", false},
	} {
		if got := isTicketedNativePTYConnect(httptest.NewRequest(tc.method, tc.target, nil)); got != tc.bypass {
			t.Errorf("%s %s bypass = %v, want %v", tc.method, tc.target, got, tc.bypass)
		}
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"cursor=-1.0", -1}, {"cursor=+6e1", 60}, {"cursor=0x10", 16}, {"cursor=0b101", 5},
		{"cursor=1.2", 0}, {"cursor=-2", 0}, {"cursor=9007199254740992", 0}, {"cursor=-1&cursor=0", 0},
	} {
		if got := nativePTYCursor(tc.query); got != tc.want {
			t.Errorf("%q cursor = %d, want %d", tc.query, got, tc.want)
		}
	}
}

func TestNativePTYWebSocket(t *testing.T) {
	handler, _ := newPromptRuntimeServer(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := handler.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	const password = "test-pty-password"
	server := httptest.NewServer(authorize(auth.Config{Username: "opencode", Password: password}, handler))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	request := func(method, route, body string, basic bool, headers http.Header, status int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+route, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if basic {
			req.SetBasicAuth("opencode", password)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for key, values := range headers {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status {
			t.Fatalf("%s %s: got %d, want %d, body %s, error %v", method, route, res.StatusCode, status, data, err)
		}
		return data
	}
	var created struct {
		Data struct{ ID string } `json:"data"`
	}
	const script = `stty -echo; printf '%s\n' 'BEFORE-😀'; while IFS= read -r line; do case "$line" in quit) exit 0;; esac; printf 'INPUT=[%s]\n' "$line"; done`
	payload, err := json.Marshal(map[string]any{"command": "/bin/sh", "args": []string{"-c", script}})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(request(http.MethodPost, "/api/pty", string(payload), true, nil, http.StatusOK), &created); err != nil {
		t.Fatal(err)
	}
	base := "/api/pty/" + created.Data.ID
	tokenRoute, connectRoute := base+"/connect-token", base+"/connect"
	ticketHeader := http.Header{"X-Opencode-Ticket": {"1"}}
	request(http.MethodPost, tokenRoute, "", false, ticketHeader, http.StatusUnauthorized)
	request(http.MethodPost, tokenRoute, "", true, nil, http.StatusForbidden)
	request(http.MethodPost, tokenRoute, "", true, http.Header{"X-Opencode-Ticket": {"1"}, "Origin": {"https://foreign.invalid"}}, http.StatusForbidden)
	mint := func() string {
		t.Helper()
		var result struct{ Data nativePTYToken }
		if err := json.Unmarshal(request(http.MethodPost, tokenRoute, "", true, ticketHeader, http.StatusOK), &result); err != nil || result.Data.Ticket == "" {
			t.Fatalf("ticket = %#v, error = %v", result, err)
		}
		return result.Data.Ticket
	}
	upgrade := func(query url.Values) *websocket.Conn {
		t.Helper()
		socket, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+connectRoute+"?"+query.Encode(), nil)
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = socket.CloseNow() })
		return socket
	}
	ticket := mint()
	query := url.Values{"ticket": {ticket}}
	wrongScope := url.Values{"ticket": {ticket}, "location[directory]": {"/does-not-exist-in-pty-fixture"}}
	request(http.MethodGet, connectRoute+"?"+wrongScope.Encode(), "", false, nil, http.StatusForbidden)
	request(http.MethodGet, connectRoute+"?"+query.Encode(), "", false, http.Header{"Origin": {"https://foreign.invalid"}}, http.StatusForbidden)
	first := upgrade(query)
	readNativePTYText(ctx, t, first, "BEFORE-😀\r\n")
	_ = first.CloseNow()
	request(http.MethodGet, connectRoute+"?"+query.Encode(), "", true, nil, http.StatusForbidden)

	resumed := upgrade(url.Values{"ticket": {mint()}, "cursor": {"7"}})
	kind, data, err := resumed.Read(ctx)
	if err != nil || kind != websocket.MessageText || string(data) != "😀\r\n" {
		t.Fatalf("replay kind=%v output=%q error=%v", kind, data, err)
	}
	kind, data, err = resumed.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || !bytes.Equal(data, []byte("\x00{\"cursor\":11}")) {
		t.Fatalf("cursor kind=%v output=%q error=%v", kind, data, err)
	}
	for _, input := range []struct {
		kind websocket.MessageType
		data string
	}{{websocket.MessageBinary, "\xff"}, {websocket.MessageText, "text-😀\n"}, {websocket.MessageBinary, "\ufeffbinary-😀\n"}} {
		if err := resumed.Write(ctx, input.kind, []byte(input.data)); err != nil {
			t.Fatal(err)
		}
	}
	if got := readNativePTYText(ctx, t, resumed, "INPUT=[binary-😀]\r\n"); got != "INPUT=[text-😀]\r\nINPUT=[binary-😀]\r\n" {
		t.Fatalf("PTY input transcript = %q", got)
	}
	if err := resumed.Write(ctx, websocket.MessageBinary, []byte("quit\n")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resumed.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("PTY exit close = %v", err)
	}
	exited := upgrade(url.Values{"ticket": {mint()}})
	if _, _, err := exited.Read(ctx); websocket.CloseStatus(err) != websocket.StatusCode(4404) ||
		!strings.Contains(fmt.Sprint(err), "session exited") {
		t.Fatalf("retained shell attach close = %v", err)
	}
	if err := json.Unmarshal(request(http.MethodPost, "/api/pty", string(payload), true, nil, http.StatusOK), &created); err != nil {
		t.Fatal(err)
	}
	base = "/api/pty/" + created.Data.ID
	tokenRoute, connectRoute = base+"/connect-token", base+"/connect"
	attached := upgrade(url.Values{"ticket": {mint()}})
	readNativePTYText(ctx, t, attached, "BEFORE-😀\r\n")
	request(http.MethodDelete, "/api/debug/location", "", true, nil, http.StatusNoContent)
	request(http.MethodGet, base, "", true, nil, http.StatusNotFound)
	for {
		if _, _, err := attached.Read(ctx); err != nil {
			if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				t.Fatalf("location eviction close = %v", err)
			}
			break
		}
	}
}

func readNativePTYText(ctx context.Context, t *testing.T, socket *websocket.Conn, marker string) string {
	t.Helper()
	var text strings.Builder
	for !strings.Contains(text.String(), marker) {
		kind, data, err := socket.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if kind == websocket.MessageText {
			text.Write(data)
		}
	}
	return text.String()
}
