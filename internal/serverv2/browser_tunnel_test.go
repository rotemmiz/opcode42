package serverv2

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/rotemmiz/opcode42/internal/auth"
)

const browserFixtureSession = "ses_browser_tunnel_fixture"

type browserFixturePeer struct {
	done chan struct{}
	call func(context.Context, string, any) error
}

func (peer *browserFixturePeer) BrowserDone() <-chan struct{} { return peer.done }

func (peer *browserFixturePeer) CallBrowser(ctx context.Context, method string, params any) error {
	if peer.call == nil {
		return errBrowserTunnel
	}
	return peer.call(ctx, method, params)
}

func browserFixture(t *testing.T) (*Server, browserBinding) {
	t.Helper()
	server, _ := newPromptRuntimeServer(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	owner := &browserFixturePeer{done: make(chan struct{})}
	callPromptAPI(t, server, http.MethodPost, "/api/session", `{"id":"`+browserFixtureSession+`"}`, http.StatusOK)
	return server, browserBinding{owner, server.browser.writer.cwd, browserAttachment{browserFixtureSession, "desktop", 1}}
}

func browserFixtureIssue(t *testing.T, tunnel *browserTunnel, binding browserBinding) string {
	t.Helper()
	payload := map[string]any{"sessionID": binding.SessionID, "connectionID": binding.ConnectionID, "generation": binding.Generation,
		"protocol": 1, "location": map[string]string{"directory": binding.directory}}
	result, err := tunnel.callback(t.Context(), binding.directory, binding.owner, "browser.ticket.issue", browserFixtureJSON(t, payload))
	if err != nil {
		t.Fatal(err)
	}
	issued := result.(map[string]any)
	if issued["path"] != browserTunnelPath || issued["protocol"] != 1 || issued["expiresIn"] != 30 {
		t.Fatalf("unexpected issued ticket descriptor %v", issued)
	}
	return issued["ticket"].(string)
}

func browserFixtureJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBrowserTunnelTicketLifetimeAndGeneration(t *testing.T) {
	server, binding := browserFixture(t)
	tunnel := server.browser
	ticket := browserFixtureIssue(t, tunnel, binding)
	var attempts sync.WaitGroup
	var used atomic.Int32
	for range 8 {
		attempts.Go(func() {
			if socket := tunnel.claim(t.Context(), ticket, binding.SessionID, binding.ConnectionID, binding.directory); socket != nil {
				used.Add(1)
				tunnel.removeSocket(socket)
			}
		})
	}
	attempts.Wait()
	if used.Load() != 1 {
		t.Fatalf("ticket authorized %d claims", used.Load())
	}
	ticket = browserFixtureIssue(t, tunnel, binding)
	tunnel.mu.Lock()
	expired := tunnel.tickets[ticket]
	expired.expires = time.Now().Add(-time.Second)
	tunnel.tickets[ticket] = expired
	tunnel.mu.Unlock()
	claim := func(ticket string) *browserSocket {
		return tunnel.claim(t.Context(), ticket, binding.SessionID, binding.ConnectionID, binding.directory)
	}
	if socket := claim(ticket); socket != nil {
		t.Fatal("expired ticket was accepted")
	}
	ticket = browserFixtureIssue(t, tunnel, binding)
	tunnel.revoke(binding)
	if socket := claim(ticket); socket != nil {
		t.Fatal("revoked ticket was accepted")
	}
	if _, err := tunnel.issue(t.Context(), binding); !errors.Is(err, errBrowserTunnel) {
		t.Fatalf("revoked generation reissued a ticket: %v", err)
	}
	binding.Generation++
	ticket = browserFixtureIssue(t, tunnel, binding)
	close(binding.owner.(*browserFixturePeer).done)
	if socket := claim(ticket); socket != nil {
		t.Fatal("ticket from a stopped worker was accepted")
	}
}

func TestBrowserTunnelUpgrade(t *testing.T) {
	server, binding := browserFixture(t)
	tunnel := server.browser
	const password = "fixture-browser-password"
	httpServer := httptest.NewServer(authorize(auth.Config{Username: "opencode", Password: password}, server))
	t.Cleanup(httpServer.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	owner := binding.owner.(*browserFixturePeer)
	opened := make(chan string, 2)
	ended := make(chan browserSocketEnd, 2)
	observed := make(chan []byte, 2)
	owner.call = func(ctx context.Context, method string, params any) error {
		switch method {
		case "browser.socket.accept":
			opened <- params.(map[string]string)["id"]
			<-ctx.Done()
			return ctx.Err()
		case "browser.socket.message":
			data := browserFixtureJSON(t, params)
			var frame struct{ Data []byte }
			if err := json.Unmarshal(data, &frame); err != nil {
				return err
			}
			observed <- frame.Data
			return tunnel.socketOperation(ctx, owner, "browser.socket.write", data)
		case "browser.socket.end":
			ended <- params.(browserSocketEnd)
		}
		return nil
	}
	base := "ws" + strings.TrimPrefix(httpServer.URL, "http")
	query := url.Values{"location[directory]": {binding.directory}}
	target := browserTunnelPath + "?" + query.Encode()
	headers := http.Header{
		browserTicketHeader: {browserFixtureIssue(t, tunnel, binding)}, "X-Opencode-Browser-Session": {binding.SessionID},
		"X-Opencode-Browser-Connection": {binding.ConnectionID}, "X-Opencode-Browser-Protocol": {"1"},
	}
	dial := func(path string, headers http.Header, status int) *websocket.Conn {
		t.Helper()
		conn, response, err := websocket.Dial(ctx, base+path, &websocket.DialOptions{HTTPHeader: headers})
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if status == http.StatusSwitchingProtocols && err == nil {
			t.Cleanup(func() { _ = conn.CloseNow() })
			return conn
		}
		if conn != nil || response == nil || response.StatusCode != status {
			t.Fatalf("upgrade %s: response %v, error %v, want HTTP %d", path, response, err, status)
		}
		return nil
	}
	dial("/api/info", headers, http.StatusUnauthorized)
	dial(browserTunnelPath+"/?"+query.Encode(), headers, http.StatusUnauthorized)
	noTicket := headers.Clone()
	noTicket.Del(browserTicketHeader)
	noTicket.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("opencode:"+password)))
	dial(target, noTicket, http.StatusForbidden)
	dial(target+"&t%69cket=duplicate", headers, http.StatusForbidden)
	dial(target+"&location[workspace]=foreign", headers, http.StatusForbidden)
	dial(browserTunnelPath+"?location[directory]="+url.QueryEscape(t.TempDir()), headers, http.StatusForbidden)
	for field, value := range map[string]string{"Origin": "https://untrusted.example", "X-Opencode-Browser-Session": "ses_wrong",
		"X-Opencode-Browser-Connection": "wrong", "X-Opencode-Browser-Protocol": "2"} {
		wrong := headers.Clone()
		wrong.Set(field, value)
		dial(target, wrong, http.StatusForbidden)
	}
	conn := dial(target, headers, http.StatusSwitchingProtocols)
	dial(target, headers, http.StatusForbidden)
	awaitSocket := func() string {
		t.Helper()
		select {
		case id := <-opened:
			return id
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return ""
		}
	}
	id := awaitSocket()
	message := browserFixtureJSON(t, map[string]string{"id": id})
	if err := tunnel.socketOperation(ctx, &browserFixturePeer{done: make(chan struct{})}, "browser.socket.ready", message); err == nil {
		t.Fatal("another worker took ownership of the socket")
	}
	payload := []byte{1, 0, 127, 255}
	if err := conn.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatal(err)
	}
	select {
	case <-observed:
		t.Fatal("frame arrived before the worker attached its consumer")
	case <-time.After(25 * time.Millisecond):
	}
	if err := tunnel.socketOperation(ctx, owner, "browser.socket.ready", message); err != nil {
		t.Fatal(err)
	}
	oversized := browserFixtureJSON(t, map[string]any{"id": id, "data": make([]byte, browserFrameLimit+1)})
	if err := tunnel.socketOperation(ctx, owner, "browser.socket.write", oversized); err == nil {
		t.Fatal("oversized private frame was written")
	}
	kind, reply, err := conn.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || !bytes.Equal(reply, payload) {
		t.Fatalf("echo = %v, %x, %v", kind, reply, err)
	}
	unused := browserFixtureIssue(t, tunnel, binding)
	tunnel.revoke(binding)
	headers.Set(browserTicketHeader, unused)
	dial(target, headers, http.StatusForbidden)
	closure := browserFixtureJSON(t, browserSocketEnd{id, 4002, "replaced"})
	if err := tunnel.socketOperation(ctx, owner, "browser.socket.close", closure); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != 4002 {
		t.Fatalf("replacement close = %v", err)
	}
	select {
	case event := <-ended:
		if event.Code != 4002 || event.ID != id {
			t.Fatalf("worker close event = %+v", event)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	binding.Generation++
	headers.Set(browserTicketHeader, browserFixtureIssue(t, tunnel, binding))
	conn = dial(target, headers, http.StatusSwitchingProtocols)
	id = awaitSocket()
	if err := tunnel.socketOperation(ctx, owner, "browser.socket.ready", browserFixtureJSON(t, map[string]string{"id": id})); err != nil {
		t.Fatal(err)
	}
	unused = browserFixtureIssue(t, tunnel, binding)
	callPromptAPI(t, server, http.MethodDelete, "/api/debug/location?"+query.Encode(), "", http.StatusNoContent)
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusServiceRestart {
		t.Fatalf("location eviction close = %v", err)
	}
	headers.Set(browserTicketHeader, unused)
	dial(target, headers, http.StatusForbidden)
	binding.Generation++
	headers.Set(browserTicketHeader, browserFixtureIssue(t, tunnel, binding))
	callPromptAPI(t, server, http.MethodDelete, "/api/session/"+binding.SessionID, "", http.StatusNoContent)
	dial(target, headers, http.StatusForbidden)
}
