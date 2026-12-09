package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func nativeScrollModel(t *testing.T) Model {
	t.Helper()
	m := NewV2(Config{URL: "http://unused.test", SessionID: "ses_scroll"})
	t.Cleanup(m.Close)
	m.screen, m.width, m.height = ScreenSession, 80, 20
	m.store.sessions = []Session{{ID: m.cfg.SessionID, Title: "Scroll fixture"}}
	m.nativeStream = &openv2.EventStream{}

	items := make([]wireWithParts, 0, 24)
	for i := 1; i <= 24; i++ {
		items = append(items, nativeScrollMessage(m.cfg.SessionID, i, fmt.Sprintf("Stored transcript row %02d", i)))
	}
	m, _ = step(t, m, nativeHistoryMsg{client: m.native, session: m.cfg.SessionID, items: items})
	return m
}

func nativeScrollMessage(session string, seq int, text string) wireWithParts {
	id := fmt.Sprintf("msg_seed_%02d", seq)
	return wireWithParts{
		Info: Message{ID: id, SessionID: session, Role: "user", Created: float64(seq + 1)},
		Parts: []Part{
			{ID: id + ":text", SessionID: session, MessageID: id, Type: "text", Text: text},
		},
	}
}

func nativeScrollFrame(t *testing.T, m Model, eventType, delta string) Model {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"sessionID": m.cfg.SessionID, "assistantMessageID": "msg_live",
		"ordinal": 0, "started": 100, "delta": delta,
	})
	if err != nil {
		t.Fatal(err)
	}
	m, _ = step(t, m, nativeFrameMsg{stream: m.nativeStream,
		frame: openv2.Event{Type: eventType, Created: 100, Data: data}})
	return m
}

func nativeScrollViewport(m Model) string {
	return stripANSI(m.frameStreamLines(m.bodyLines, m.scrollBodyHeight()))
}

func TestNativeStreamKeepsScrolledViewportAndFollowsEnd(t *testing.T) {
	m := nativeScrollModel(t)
	m = nativeScrollFrame(t, m, "session.step.started", "")
	m = nativeScrollFrame(t, m, "session.text.delta", "Initial streamed reply.")
	m, _ = step(t, m, wheelUp())
	m, _ = step(t, m, wheelUp())
	before := nativeScrollViewport(m)
	if !strings.Contains(before, "Stored transcript row") || m.scroll.AtTail() {
		t.Fatal("fixture should show older transcript content")
	}

	rowCount := len(m.bodyLines)
	m = nativeScrollFrame(t, m, "session.text.delta", "\n\nNew streamed paragraph.\n\nAnother paragraph.\n\nLatest streamed marker.")
	if len(m.bodyLines) <= rowCount {
		t.Fatal("fixture delta did not add display rows")
	}
	if after := nativeScrollViewport(m); after != before {
		t.Errorf("stream moved the scrolled viewport from %q to %q", firstLine(before), firstLine(after))
	}

	m, _ = step(t, m, key("end"))
	if !m.scroll.AtTail() || !strings.Contains(nativeScrollViewport(m), "Latest streamed marker") {
		t.Fatal("End should return to the live tail")
	}
	m = nativeScrollFrame(t, m, "session.text.delta", "\n\nTail continues.")
	if !m.scroll.AtTail() || !strings.Contains(nativeScrollViewport(m), "Tail continues") {
		t.Fatal("new streamed rows should continue following the tail")
	}
}

func TestNativeStreamKeepsScrolledViewportAfterTallerResize(t *testing.T) {
	m := nativeScrollModel(t)
	m = nativeScrollFrame(t, m, "session.step.started", "")
	m = nativeScrollFrame(t, m, "session.text.delta", "Initial streamed reply.")
	m.scroll.ToTop(len(m.bodyLines), m.scrollBodyHeight())

	m, _ = step(t, m, tea.WindowSizeMsg{Width: m.width, Height: m.height + 4})
	m, _ = step(t, m, resizeSettleMsg{gen: m.resizeGen})
	before := nativeScrollViewport(m)
	if !strings.Contains(before, "Stored transcript row 01") {
		t.Fatal("fixture should show the oldest loaded content after resizing")
	}

	m = nativeScrollFrame(t, m, "session.text.delta", strings.Repeat("\n\nNew streamed paragraph.", 8))
	if after := nativeScrollViewport(m); after != before {
		t.Errorf("stream moved the viewport after a taller resize. Before %q, after %q", before, after)
	}
}

func TestNativeLatestHistoryKeepsScrollAndHomeLoadsOlderPage(t *testing.T) {
	m := nativeScrollModel(t)
	m, _ = step(t, m, key("pgup"))
	m, _ = step(t, m, key("pgup"))
	before := nativeScrollViewport(m)
	m, _ = step(t, m, nativeHistoryMsg{client: m.native, session: m.cfg.SessionID,
		items: []wireWithParts{nativeScrollMessage(m.cfg.SessionID, 25, "New durable tail row")}, cursor: "older"})
	if after := nativeScrollViewport(m); after != before {
		t.Errorf("latest-history refresh moved the viewport from %q to %q", firstLine(before), firstLine(after))
	}

	m, cmd := step(t, m, key("home"))
	if cmd == nil || m.nativeHistoryCursor != "" {
		t.Fatal("Home should request the older page")
	}
	m, _ = step(t, m, wheelUp())
	m, _ = step(t, m, key("pgup"))
	m, _ = step(t, m, nativeHistoryMsg{client: m.native, session: m.cfg.SessionID, requested: "older", cursor: "earliest",
		items: []wireWithParts{nativeScrollMessage(m.cfg.SessionID, 0, "First older transcript row")}})
	home := nativeScrollViewport(m)
	top := m
	top.scroll.ToTop(len(m.bodyLines), m.scrollBodyHeight())
	if home != nativeScrollViewport(top) || !strings.Contains(home, "First older transcript row") {
		t.Fatal("Home should pin the viewport to the top after fetching older history")
	}

	m, _ = step(t, m, key("pgdown"))
	if after := nativeScrollViewport(m); after == home {
		t.Fatal("PageDown should leave the top after loading earlier history")
	}

	m, cmd = step(t, m, key("home"))
	if cmd == nil {
		t.Fatal("Home should request the next older page")
	}
	m, _ = step(t, m, wheelDown())
	before = nativeScrollViewport(m)
	if before == home {
		t.Fatal("the wheel should leave Home while the older page is loading")
	}
	m, _ = step(t, m, nativeHistoryMsg{client: m.native, session: m.cfg.SessionID, requested: "earliest",
		items: []wireWithParts{nativeScrollMessage(m.cfg.SessionID, -1, "Earliest transcript row")}})
	if after := nativeScrollViewport(m); after != before {
		t.Fatal("a delayed older page moved the viewport after manual scrolling")
	}
}

func TestNativeScrollDoesNotCarryToAnotherSession(t *testing.T) {
	m := nativeScrollModel(t)
	m, _ = step(t, m, key("pgup"))
	previous := m.cfg.SessionID
	m, _ = m.openSession("ses_other")
	if !m.scroll.AtTail() {
		t.Fatal("opening a session should start at its live tail")
	}
	m, _ = step(t, m, nativeHistoryMsg{client: m.native, session: previous,
		items: []wireWithParts{nativeScrollMessage(previous, 25, "Old session reply")}})
	m, _ = step(t, m, nativeHistoryMsg{client: m.native, session: m.cfg.SessionID, epoch: m.nativeHistoryEpoch,
		items: []wireWithParts{nativeScrollMessage(m.cfg.SessionID, 1, "New session reply")}})
	view := nativeScrollViewport(m)
	if !m.scroll.AtTail() || !strings.Contains(view, "New session reply") || strings.Contains(view, "Old session reply") {
		t.Fatalf("route changed while preserving an unrelated viewport: %q", view)
	}
}
