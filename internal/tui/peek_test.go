package tui

import (
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestExcerptText_Caps(t *testing.T) {
	long := strings.Repeat("x", previewMaxTextBytes+100)
	got := excerptText(long)
	if len(got) > previewMaxTextBytes+40 {
		t.Fatalf("excerpt too long: %d", len(got))
	}
	if !strings.Contains(got, "truncated") {
		t.Fatal("expected truncation marker")
	}
	many := strings.Repeat("line\n", previewMaxTextLines+10)
	got = excerptText(many)
	if strings.Count(got, "\n") > previewMaxTextLines+2 {
		t.Fatalf("too many lines: %d", strings.Count(got, "\n"))
	}
}

func TestDownscaleImage(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 1000, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 1000; x++ {
			img.Set(x, y, color.NRGBA{R: 255, A: 255})
		}
	}
	out := downscaleImage(img, 480)
	b := out.Bounds()
	if b.Dx() > 480 || b.Dy() > 480 {
		t.Fatalf("downscale failed: %dx%d", b.Dx(), b.Dy())
	}
	if imageRowBudget(out) > inlineImageMaxRows {
		t.Fatalf("row budget %d > max", imageRowBudget(out))
	}
}

func TestPeek_ToggleAndLightbox(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	m = m.openPeekText("demo.go", "text", "package main\nfunc main() {}\n")
	if !m.peek.open || m.peek.kind != peekText {
		t.Fatal("expected text peek open")
	}
	view := m.peekView()
	if !strings.Contains(stripANSI(view), "demo.go") {
		t.Fatalf("peek missing title: %q", stripANSI(view))
	}
	m.peek.kind = peekImage
	m.peek.imageURL = "data:image/png;base64,xx"
	m, _ = m.handlePeekKey(tea.KeyPressMsg{Code: tea.KeyEnter, Text: "enter"})
	if !m.peek.lightbox {
		t.Fatal("enter on image should open lightbox")
	}
	m, _ = m.handlePeekKey(tea.KeyPressMsg{Code: tea.KeyEsc, Text: "esc"})
	if m.peek.lightbox {
		t.Fatal("esc should leave lightbox")
	}
}

func TestPeek_LeaderChord(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	m.leader = true
	next, _ := m.handleLeaderKey(tea.KeyPressMsg{Code: 'j', Text: "j"})
	nm := next.(Model)
	if !nm.peek.open {
		t.Fatal("ctrl+x j should open peek")
	}
	nm.leader = true
	next, _ = nm.handleLeaderKey(tea.KeyPressMsg{Code: 'z', Text: "z"})
	nm = next.(Model)
	if !nm.immersive.cinema {
		t.Fatal("ctrl+x z should enable cinema")
	}
	if nm.sidebarVisible() {
		t.Fatal("cinema should hide sidebar")
	}
}

func TestPeek_ReadsScopedText(t *testing.T) {
	const directory = "/workspace/project"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/fs/read/foo.go" {
			t.Errorf("unexpected file read: %s %s", r.Method, r.URL.Path)
		}
		if got := r.URL.Query().Get("location[directory]"); got != directory {
			t.Errorf("file read location = %q, want %q", got, directory)
		}
		if got := r.Header.Get("Range"); got != "bytes=0-32768" {
			t.Errorf("file read range = %q", got)
		}
		_, _ = w.Write([]byte("hello\nworld"))
	}))
	defer server.Close()
	m := NewV2(Config{URL: server.URL, Directory: directory})
	t.Cleanup(m.Close)
	m.serverVersion = "2.4.5"
	m, cmd := m.openPeekPath(directory+"/foo.go", 0)
	if m.peek.kind != peekLoading || cmd == nil {
		t.Fatal("opening a path should fetch a preview")
	}
	m, _ = step(t, m, cmd())
	if m.peek.kind != peekText || m.peek.text != "hello\nworld" {
		t.Fatalf("got kind=%v text=%q", m.peek.kind, m.peek.text)
	}
}

func TestStage_PinnedIdle(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.immersive.stagePinned = true
	view := m.toolStageView(60)
	if view == "" || !strings.Contains(stripANSI(view), "STAGE") {
		t.Fatalf("pinned stage should render, got %q", stripANSI(view))
	}
}
