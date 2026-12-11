package tui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func step(t *testing.T, m Model, msg tea.Msg) (Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	m2 := next.(Model)
	// WindowSizeMsg coalesces the O(transcript) body rebuild onto a settle
	// tick. Unit tests assert on settled layout, so flush synchronously and
	// drop the Tick (resizePending clears so a late Tick is a no-op).
	if _, ok := msg.(tea.WindowSizeMsg); ok && m2.resizePending {
		settled, settleCmd := m2.Update(resizeSettleMsg{gen: m2.resizeGen})
		return settled.(Model), settleCmd
	}
	return m2, cmd
}

// openSes binds the model to a root session id so pendingPermission /
// pendingQuestion scope matches (plan 08f H18). Most unit tests use
// ses_1 — the default sessionID in permEvent/questionEvent helpers.
func openSes(m Model, id string) Model {
	m.cfg.SessionID = id
	m.screen = ScreenSession
	for _, s := range m.store.sessions {
		if s.ID == id {
			return m
		}
	}
	m.store.sessions = append(m.store.sessions, Session{ID: id})
	return m
}

func TestNew_BuildsClient(t *testing.T) {
	m := NewV2(Config{URL: "http://127.0.0.1:4096", Directory: "/tmp"})
	defer m.Close()
	if m.native == nil {
		t.Fatal("client not built")
	}
	if m.conn != Connecting {
		t.Fatalf("initial conn = %v, want Connecting", m.conn)
	}
}

func TestNativeStreamRetriesAndResetsBackoff(t *testing.T) {
	var opens atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/event" {
			t.Errorf("stream requested %q", r.URL.Path)
		}
		if opens.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"evt_1\",\"type\":\"server.connected\",\"data\":{}}\n\n"+
			"data: {\"id\":\"evt_2\",\"type\":\"server.heartbeat\",\"data\":{}}\n\n")
	}))
	defer server.Close()
	m := NewV2(Config{URL: server.URL})
	defer m.Close()
	open := openNativeStreamCmd(m.ctx, m.native)
	m, retry := step(t, m, open())
	if m.conn != Reconnecting || m.attempt != 1 || retry == nil {
		t.Fatalf("failed open must retry, state=%v attempt=%d", m.conn, m.attempt)
	}
	m, retry = step(t, m, nativeReconnectMsg{client: m.native})
	m, _ = step(t, m, retry())
	if m.conn != Connected || m.attempt != 0 || m.nativeStream == nil {
		t.Fatalf("successful reopen must reset backoff, state=%v attempt=%d", m.conn, m.attempt)
	}
	read := readNativeFrameCmd(m.nativeStream)
	m, _ = step(t, m, read())
	if m.eventCount != 1 {
		t.Fatalf("unexpected count after one V2 event: %d", m.eventCount)
	}
	m, retry = step(t, m, read())
	if m.conn != Reconnecting || m.nativeStream != nil || retry == nil {
		t.Fatal("EOF must release the stream and schedule another connection")
	}
}

func TestUpdate_WindowSizeAndQuit(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	if m.width != 80 || m.height != 24 {
		t.Fatalf("size = %dx%d", m.width, m.height)
	}
	// q quits (stream is nil, so no Close panic).
	_, cmd := step(t, m, tea.KeyPressMsg{Code: 'q', Text: "q"})
	if cmd == nil {
		t.Fatal("q should return a quit command")
	}
}

func TestViewSplash_RendersWordmark(t *testing.T) {
	m := New(Config{URL: "http://127.0.0.1:4096"})
	if !strings.Contains(m.renderView(), "opcode42") {
		t.Fatalf("splash missing wordmark: %q", m.renderView())
	}
}
