package serverv2

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

const (
	// Pinned StreamWire maxPayload includes the 10-byte header and 1 KiB overhead.
	browserFrameLimit     = 64*1024 + 10 + 1024
	browserSocketTimeout  = 10 * time.Second
	browserEndTimeout     = time.Second
	browserRevokeDeadline = 2 * time.Second
)

type browserSocketEnd struct {
	ID     string               `json:"id"`
	Code   websocket.StatusCode `json:"code"`
	Reason string               `json:"reason"`
}

type browserSocket struct {
	browserBinding
	id    string
	ctx   context.Context
	stop  context.CancelFunc
	ready chan struct{}

	mu      sync.Mutex
	conn    *websocket.Conn
	started bool
	revoked bool
	writing bool
	closing browserSocketEnd
}

func newBrowserSocket(ctx context.Context, binding browserBinding) *browserSocket {
	ctx, stop := context.WithCancel(ctx)
	return &browserSocket{browserBinding: binding, id: rand.Text(), ctx: ctx, stop: stop, ready: make(chan struct{})}
}

func (tunnel *browserTunnel) socketOperation(ctx context.Context, owner browserTunnelPeer,
	method string, raw json.RawMessage,
) error {
	var input struct {
		browserSocketEnd
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return errBrowserTunnel
	}
	tunnel.mu.Lock()
	socket := tunnel.sockets[input.ID]
	tunnel.mu.Unlock()
	if socket == nil || socket.owner != owner {
		return errBrowserTunnel
	}
	switch method {
	case "browser.socket.ready":
		return socket.markReady()
	case "browser.socket.write":
		if len(input.Data) > base64.StdEncoding.EncodedLen(browserFrameLimit) {
			return errBrowserTunnel
		}
		data, err := base64.StdEncoding.Strict().DecodeString(input.Data)
		if err != nil || len(data) > browserFrameLimit {
			return errBrowserTunnel
		}
		return socket.write(ctx, data)
	case "browser.socket.close":
		if !validBrowserClose(input.Code, input.Reason) {
			return errBrowserTunnel
		}
		socket.close(input.Code, input.Reason)
		return nil
	default:
		return errBrowserTunnel
	}
}

func validBrowserClose(code websocket.StatusCode, reason string) bool {
	if len(reason) > 123 || !utf8.ValidString(reason) {
		return false
	}
	return code == websocket.StatusAbnormalClosure && reason == "" ||
		code >= 1000 && code <= 1014 && code != 1004 && code != 1005 && code != 1006 ||
		code >= 3000 && code < 5000
}

func (socket *browserSocket) markReady() error {
	socket.mu.Lock()
	defer socket.mu.Unlock()
	if socket.conn == nil || socket.revoked || socket.closing.Code != 0 || socket.ctx.Err() != nil {
		return errBrowserTunnel
	}
	if !socket.started {
		socket.started = true
		close(socket.ready)
	}
	return nil
}

func (socket *browserSocket) write(ctx context.Context, data []byte) error {
	socket.mu.Lock()
	if !socket.started || socket.revoked || socket.closing.Code != 0 || socket.writing || socket.ctx.Err() != nil {
		socket.mu.Unlock()
		return errBrowserTunnel
	}
	socket.writing = true
	conn := socket.conn
	socket.mu.Unlock()
	defer func() {
		socket.mu.Lock()
		socket.writing = false
		socket.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, browserSocketTimeout)
	defer cancel()
	return conn.Write(ctx, websocket.MessageBinary, data)
}

func (socket *browserSocket) revoke() {
	socket.mu.Lock()
	if socket.revoked || socket.closing.Code != 0 {
		socket.mu.Unlock()
		return
	}
	socket.revoked = true
	started := socket.started
	socket.mu.Unlock()
	if !started {
		socket.close(browserAttachmentEnded, "attachment closed")
		return
	}
	// The plugin owns the close code, including 4002 for replacement. Bound
	// how long a revoked socket can await that close without carrying any data.
	time.AfterFunc(browserRevokeDeadline, func() {
		socket.close(browserAttachmentEnded, "attachment closed")
	})
}

func (socket *browserSocket) close(code websocket.StatusCode, reason string) {
	socket.mu.Lock()
	if socket.ctx.Err() != nil || socket.closing.Code != 0 {
		socket.mu.Unlock()
		return
	}
	socket.closing = browserSocketEnd{socket.id, code, reason}
	conn := socket.conn
	socket.mu.Unlock()
	if conn == nil {
		socket.stop()
		return
	}
	go func() {
		defer socket.stop()
		if code == websocket.StatusAbnormalClosure {
			_ = conn.CloseNow()
			return
		}
		_ = conn.Close(code, reason)
	}()
}

func (socket *browserSocket) serve(conn *websocket.Conn, token string) {
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(browserFrameLimit)
	socket.mu.Lock()
	if socket.ctx.Err() != nil || socket.closing.Code != 0 {
		end := socket.closing
		socket.mu.Unlock()
		if end.Code != 0 && end.Code != websocket.StatusAbnormalClosure {
			_ = conn.Close(end.Code, end.Reason)
		}
		return
	}
	socket.conn = conn
	socket.mu.Unlock()

	// Let the worker handle socket.end before interrupting its attachment fiber.
	acceptCtx, cancelAccept := context.WithCancel(context.WithoutCancel(socket.ctx))
	defer cancelAccept()
	accepted := make(chan struct{})
	go func() {
		_ = socket.owner.CallBrowser(acceptCtx, "browser.socket.accept", map[string]string{"id": socket.id, "ticket": token})
		close(accepted)
		socket.close(browserAttachmentEnded, "attachment closed")
	}()
	end := browserSocketEnd{ID: socket.id, Code: websocket.StatusAbnormalClosure}
	defer func() {
		socket.mu.Lock()
		if socket.closing.Code != 0 {
			end = socket.closing
		}
		socket.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(socket.ctx), browserEndTimeout)
		defer cancel()
		_ = socket.owner.CallBrowser(ctx, "browser.socket.end", end)
	}()
	timer := time.NewTimer(browserSocketTimeout)
	defer timer.Stop()
	select {
	case <-socket.ready:
		timer.Stop()
	case <-accepted:
		return
	case <-socket.ctx.Done():
		return
	case <-timer.C:
		return
	}
	for {
		kind, data, err := conn.Read(socket.ctx)
		if err != nil {
			var closed websocket.CloseError
			if errors.As(err, &closed) {
				end.Code, end.Reason = closed.Code, closed.Reason
			}
			return
		}
		if kind != websocket.MessageBinary {
			end.Code, end.Reason = websocket.StatusUnsupportedData, "expected binary data"
			_ = conn.Close(end.Code, end.Reason)
			return
		}
		socket.mu.Lock()
		live := !socket.revoked && socket.closing.Code == 0
		socket.mu.Unlock()
		if !live {
			continue
		}
		ctx, cancel := context.WithTimeout(socket.ctx, browserSocketTimeout)
		err = socket.owner.CallBrowser(ctx, "browser.socket.message", struct {
			ID   string `json:"id"`
			Data []byte `json:"data"`
		}{socket.id, data})
		cancel()
		if err != nil {
			return
		}
	}
}
