package tui

// peek.go — plan 08i §B/C/D: peek pane + lightbox + path/file open + fetch.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	opcode42client "github.com/rotemmiz/opcode42/sdk/go"
)

// peekKind discriminates peek content.
type peekKind int

const (
	peekNone peekKind = iota
	peekText
	peekImage
	peekMeta
	peekError
	peekLoading
)

// peekLayout is right-side vs bottom split.
type peekLayout int

const (
	peekLayoutRight peekLayout = iota
	peekLayoutBottom
)

const (
	peekMinCols       = 28
	peekDefaultCols   = 42
	peekBottomRows    = 12
	peekGhostDuration = 800 * time.Millisecond
)

// peekState is the global peek/lightbox surface (plan 08i: one peek, not a stack).
type peekState struct {
	open      bool
	focused   bool
	lightbox  bool
	layout    peekLayout
	kind      peekKind
	title     string
	subtitle  string
	text      string
	path      string
	imageURL  string // data URL when kind=image
	scroll    int
	lineHint  int
	ghostLine int // 1-based; 0 = none
	ghostAt   time.Time
	source    string // part id / pending / path tag
}

func (p peekState) active() bool { return p.open }

// peekView renders the peek (or lightbox) panel string.
func (m Model) peekView() string {
	if !m.peek.open {
		return ""
	}
	s := m.styles
	ink := s.On(s.P.BgElev)
	w, h := m.peekSize()
	if w < 8 || h < 3 {
		return ""
	}
	innerW := w - 4 // border + pad
	if innerW < 4 {
		innerW = 4
	}

	title := m.peek.title
	if title == "" {
		title = "Peek"
	}
	if m.peek.lightbox {
		title = "Lightbox · " + title
	}
	var lines []string
	lines = append(lines, ink.Row(innerW, ink.Section.Render(truncate(title, innerW))))
	if m.peek.subtitle != "" {
		lines = append(lines, ink.Row(innerW, ink.Faint.Render(truncate(m.peek.subtitle, innerW))))
	}
	lines = append(lines, ink.Row(innerW, ink.Faint.Render(strings.Repeat("─", innerW))))

	bodyH := h - 4 // title + subtitle + rule + footer
	if m.peek.subtitle == "" {
		bodyH = h - 3
	}
	if bodyH < 1 {
		bodyH = 1
	}

	switch m.peek.kind {
	case peekLoading:
		lines = append(lines, ink.Row(innerW, ink.Faint.Render("loading…")))
	case peekError:
		lines = append(lines, ink.Row(innerW, ink.Ink(s.P.Red).Render(truncate(m.peek.subtitle, innerW))))
	case peekImage:
		if m.view.images && (isITerm2() || m.sixelCapability()) {
			part := Part{Mime: "image/*", URL: m.peek.imageURL, Filename: m.peek.title}
			imgLine := m.renderImagePart(part)
			lines = append(lines, imgLine)
			// Reserve blank rows for graphic height when we can estimate.
			if img, err := decodeDataURL(m.peek.imageURL); err == nil {
				for i := 1; i < imageRowBudget(downscaleImage(img, previewMaxImgPx)); i++ {
					lines = append(lines, ink.Row(innerW, ""))
				}
			}
		} else {
			lines = append(lines, ink.Row(innerW, ink.Faint.Render("🖼 image (enable ctrl+x i for pixels)")))
			if m.peek.subtitle != "" {
				lines = append(lines, ink.Row(innerW, ink.Dim.Render(truncate(m.peek.subtitle, innerW))))
			}
		}
	case peekMeta:
		lines = append(lines, ink.Row(innerW, ink.Base.Render(truncate(m.peek.text, innerW))))
	default: // peekText
		body := strings.Split(m.peek.text, "\n")
		if m.peek.scroll < 0 {
			m.peek.scroll = 0
		}
		if m.peek.scroll >= len(body) {
			m.peek.scroll = max(0, len(body)-1)
		}
		end := m.peek.scroll + bodyH
		if end > len(body) {
			end = len(body)
		}
		ghost := 0
		if m.peek.ghostLine > 0 && !m.ghostExpired() {
			ghost = m.peek.ghostLine
		}
		for i := m.peek.scroll; i < end; i++ {
			line := truncate(body[i], innerW)
			rowNum := i + 1
			styled := ink.Base.Render(line)
			if ghost > 0 && rowNum == ghost {
				styled = s.Selection.Width(innerW).Render(line)
			} else if m.peek.lineHint > 0 && rowNum == m.peek.lineHint {
				styled = ink.Accent.Render(line)
			}
			lines = append(lines, ink.Row(innerW, styled))
		}
		for len(lines) < bodyH+3 { // pad to fill panel height roughly
			lines = append(lines, ink.Row(innerW, ""))
			if len(lines) > bodyH+6 {
				break
			}
		}
	}

	footer := "j peek · esc close"
	if m.peek.lightbox {
		footer = "esc back · ± zoom"
	} else if m.peek.focused {
		footer = "esc unfocus · ↑↓ scroll"
	}
	lines = append(lines, ink.Row(innerW, ink.Faint.Render(truncate(footer, innerW))))

	panel := lipgloss.JoinVertical(lipgloss.Left, lines...)
	borderFg := s.P.Border
	if m.peek.focused || m.peek.lightbox {
		borderFg = s.P.BorderActive
	}
	return lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		BorderForeground(borderFg).
		BorderBackground(s.P.BgElev).
		Background(s.P.BgElev).
		Padding(0, 1).
		Width(w).
		Height(h).
		Render(panel)
}

func (m Model) peekSize() (w, h int) {
	if m.peek.lightbox {
		w = m.width - 4
		h = m.height - 4
		if w < 20 {
			w = max(m.width, 20)
		}
		if h < 8 {
			h = max(m.height, 8)
		}
		return w, h
	}
	if m.peek.layout == peekLayoutBottom || m.width < 100 {
		w = m.leftColumnWidth()
		if w < peekMinCols {
			w = m.width
		}
		h = peekBottomRows
		if h > m.height/2 {
			h = max(m.height/3, 6)
		}
		return w, h
	}
	// Right peek.
	w = peekDefaultCols
	if m.width < peekDefaultCols+40 {
		w = peekMinCols
	}
	h = m.height
	if h < 6 {
		h = 6
	}
	return w, h
}

func (m Model) peekPos() (x, y int) {
	if m.peek.lightbox {
		pw, ph := m.peekSize()
		return max(0, (m.width-pw)/2), max(0, (m.height-ph)/2)
	}
	if m.peek.layout == peekLayoutBottom || m.width < 100 {
		_, ph := m.peekSize()
		return streamGutter, max(0, m.height-ph-2)
	}
	pw, _ := m.peekSize()
	return max(0, m.width-pw), 0
}

func (m Model) ghostExpired() bool {
	if m.peek.ghostLine <= 0 || m.peek.ghostAt.IsZero() {
		return true
	}
	return time.Since(m.peek.ghostAt) > peekGhostDuration
}

// openPeekEmpty opens an empty help peek.
func (m Model) openPeekEmpty() Model {
	m.peek = peekState{
		open:     true,
		focused:  true,
		layout:   m.peek.layout,
		kind:     peekText,
		title:    "Peek",
		subtitle: "ctrl+x j · enter on chips · @ picker",
		text:     "Open a file chip, tool path, or @-mention to preview here.\nImages need ctrl+x i for terminal pixels.\nLightbox: enter on an image peek.",
	}
	return m
}

func (m Model) closePeek() Model {
	layout := m.peek.layout
	m.peek = peekState{layout: layout}
	return m
}

func (m Model) togglePeek() Model {
	if m.peek.open {
		if m.peek.lightbox {
			m.peek.lightbox = false
			m.peek.focused = true
			return m
		}
		if m.peek.focused {
			m.peek.focused = false
			return m
		}
		return m.closePeek()
	}
	return m.openPeekEmpty()
}

func (m Model) openPeekPath(path string, lineHint int) (Model, tea.Cmd) {
	if path == "" {
		return m, nil
	}
	m.peek.open = true
	m.peek.focused = true
	m.peek.lightbox = false
	m.peek.path = path
	m.peek.lineHint = lineHint
	m.peek.title = path
	m.peek.subtitle = "loading"
	m.peek.kind = peekLoading
	m.peek.text = ""
	m.peek.imageURL = ""
	m.peek.scroll = 0
	m.peek.source = "path:" + path
	if lineHint > 0 {
		m.peek.scroll = max(0, lineHint-3)
	}
	return m, fetchPeekPathCmd(m.ctx, m.client, path)
}

func (m Model) openPeekDataURL(title, mime, dataURL string) Model {
	m.peek.open = true
	m.peek.focused = true
	m.peek.title = title
	if title == "" {
		m.peek.title = "image"
	}
	m.peek.subtitle = mime
	m.peek.kind = peekImage
	m.peek.imageURL = dataURL
	m.peek.path = ""
	m.peek.text = ""
	m.peek.source = "data"
	return m
}

// openPeekDataURLCmd opens peek and Preview for a data-URL image.
func (m Model) openPeekDataURLCmd(title, mime, dataURLStr string) (Model, tea.Cmd) {
	m = m.openPeekDataURL(title, mime, dataURLStr)
	data, err := dataURLBytes(dataURLStr)
	if err != nil {
		return m, m.pushToast(toastError, "bad image data")
	}
	return m, tea.Batch(
		openImageExternallyCmd(mime, data),
		m.pushToast(toastInfo, "opening Preview"),
	)
}

func (m Model) openPeekText(title, subtitle, body string) Model {
	m.peek.open = true
	m.peek.focused = true
	m.peek.lightbox = false
	m.peek.kind = peekText
	m.peek.title = title
	m.peek.subtitle = subtitle
	m.peek.text = excerptText(body)
	m.peek.imageURL = ""
	m.peek.scroll = 0
	return m
}

// scheduleMentionPeek updates acPeekPath and fetches when the selected
// @-mention path changed (plan 08i §C3).
func (m Model) scheduleMentionPeek() (Model, tea.Cmd) {
	if m.ac.mode != acMention || !m.ac.open || len(m.ac.files) == 0 {
		return m, nil
	}
	sel := m.ac.sel
	if sel < 0 || sel >= len(m.ac.files) {
		return m, nil
	}
	path := m.ac.files[sel]
	if path == "" || path == m.acPeekPath {
		return m, nil
	}
	m.acPeekPath = path
	return m.openPeekPath(path, 0)
}

// openPeekFromContextModel opens peek from pending image, last tool path,
// last file part, or an empty help panel.
func (m Model) openPeekFromContextModel() (Model, tea.Cmd) {
	if len(m.pendingFiles) > 0 {
		f := m.pendingFiles[len(m.pendingFiles)-1]
		if strings.HasPrefix(f.Mime, "image/") {
			return m.openPeekDataURL(f.Filename, f.Mime, f.URL), nil
		}
	}
	if _, _, body := m.latestToolStage(); body != "" && !strings.ContainsAny(body, " \t") {
		return m.openPeekPath(body, 0)
	}
	if p := m.lastFilePart(); p != nil {
		if strings.HasPrefix(p.Mime, "image/") && p.URL != "" {
			return m.openPeekDataURL(p.Filename, p.Mime, p.URL), nil
		}
		if p.Filename != "" {
			return m.openPeekPath(p.Filename, 0)
		}
	}
	return m.openPeekEmpty(), nil
}

func (m Model) lastFilePart() *Part {
	sid := m.cfg.SessionID
	msgs := m.store.messages[sid]
	for i := len(msgs) - 1; i >= 0; i-- {
		parts := m.store.parts[msgs[i].ID]
		for j := len(parts) - 1; j >= 0; j-- {
			if parts[j].Type == "file" {
				p := parts[j]
				return &p
			}
		}
	}
	return nil
}

// fileContentWire matches sdk FileContent JSON (plan 08i §B2).
type fileContentWire struct {
	Content  string  `json:"content"`
	Encoding *string `json:"encoding,omitempty"`
	MimeType *string `json:"mimeType,omitempty"`
	Type     string  `json:"type"`
}

type peekLoadedMsg struct {
	path string
	wire fileContentWire
	err  error
}

func fetchPeekPathCmd(ctx context.Context, c *opcode42client.Opcode42Client, path string) tea.Cmd {
	return func() tea.Msg {
		if c == nil {
			return peekLoadedMsg{path: path, err: fmt.Errorf("not connected")}
		}
		q := url.Values{}
		q.Set("path", path)
		var wire fileContentWire
		err := c.GetJSON(ctx, "/file/content?"+q.Encode(), &wire)
		return peekLoadedMsg{path: path, wire: wire, err: err}
	}
}

func (m Model) applyPeekLoaded(msg peekLoadedMsg) Model {
	if !m.peek.open || m.peek.path != msg.path {
		return m // stale
	}
	if msg.err != nil {
		m.peek.kind = peekError
		m.peek.subtitle = msg.err.Error()
		m.peek.text = ""
		return m
	}
	w := msg.wire
	mime := ""
	if w.MimeType != nil {
		mime = *w.MimeType
	}
	switch w.Type {
	case "text":
		m.peek.kind = peekText
		m.peek.subtitle = mime
		if mime == "" {
			m.peek.subtitle = "text"
		}
		m.peek.text = excerptText(w.Content)
		m.peek.imageURL = ""
	case "binary":
		enc := ""
		if w.Encoding != nil {
			enc = *w.Encoding
		}
		if strings.HasPrefix(mime, "image/") && enc == "base64" {
			raw, err := base64.StdEncoding.DecodeString(w.Content)
			if err != nil {
				m.peek.kind = peekError
				m.peek.subtitle = "bad image base64"
				return m
			}
			dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw)
			m.peek.kind = peekImage
			m.peek.subtitle = mime
			m.peek.imageURL = dataURL
			m.peek.text = ""
			return m
		}
		m.peek.kind = peekMeta
		m.peek.subtitle = mime
		if mime == "" {
			m.peek.subtitle = "binary"
		}
		m.peek.text = fmt.Sprintf("%s · %d bytes (encoded)", m.peek.subtitle, len(w.Content))
		m.peek.imageURL = ""
	default:
		m.peek.kind = peekMeta
		m.peek.subtitle = w.Type
		m.peek.text = excerptText(w.Content)
	}
	return m
}

func (m Model) handlePeekKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if !m.peek.open {
		return m, nil
	}
	switch msg.String() {
	case "esc":
		if m.peek.lightbox {
			m.peek.lightbox = false
			return m, nil
		}
		if m.peek.focused {
			m.peek.focused = false
			return m, nil
		}
		return m.closePeek(), nil
	case "enter":
		if m.peek.kind == peekImage && !m.peek.lightbox {
			m.peek.lightbox = true
			m.peek.focused = true
			return m, nil
		}
	case "up", "k":
		if m.peek.focused || m.peek.lightbox {
			m.peek.scroll--
			if m.peek.scroll < 0 {
				m.peek.scroll = 0
			}
			return m, nil
		}
	case "down", "j":
		if m.peek.focused || m.peek.lightbox {
			m.peek.scroll++
			return m, nil
		}
	case "+", "=":
		// Zoom stub: re-open image with note (throwaway).
		if m.peek.kind == peekImage {
			m.status = "peek zoom: +"
			return m.rerenderChrome(), nil
		}
	case "-", "_":
		if m.peek.kind == peekImage {
			m.status = "peek zoom: -"
			return m.rerenderChrome(), nil
		}
	}
	return m, nil
}
