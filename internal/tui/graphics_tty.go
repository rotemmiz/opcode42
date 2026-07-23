package tui

// graphics_tty.go — plan 08i: show images despite canvas stripping OSC/DCS.
//
// Fact: lipgloss Canvas.Render() drops `\x1b]1337…` / sixel DCS from layers
// (cells only keep SGR). A one-shot /dev/tty write also fails — Bubble Tea's
// alt-screen full redraw wipes it on the next frame.
//
// Working approach: append raw graphics escapes to the string returned by
// View() AFTER canvas.Render(). Bubble Tea writes those bytes to the tty, so
// OSC/DCS survive. The image appears just below the UI and is re-emitted
// every redraw (slight flicker; dogfood-quality).

import (
	"strconv"
	"strings"
)

// graphicsAfterFrame returns raw iTerm/Sixel escapes to append after the
// canvas frame. Empty when images are off or nothing to show.
func (m Model) graphicsAfterFrame() string {
	if !m.view.images {
		return ""
	}
	if !isITerm2() && !m.sixelCapability() {
		return ""
	}
	p, ok := m.imageToShow()
	if !ok {
		return ""
	}
	var esc string
	switch {
	case isITerm2():
		esc = m.renderITerm2ImageSized(p, 40, 12)
	case m.sixelCapability():
		esc = m.renderSixelImage(p)
	}
	if !containsESC(esc) {
		return ""
	}
	return "\n\n" + esc + "\n"
}

// imageToShow picks one image: peek > pending paste > last file part.
func (m Model) imageToShow() (Part, bool) {
	if m.peek.open && m.peek.kind == peekImage && m.peek.imageURL != "" {
		return Part{Mime: "image/png", URL: m.peek.imageURL, Filename: m.peek.title}, true
	}
	for i := len(m.pendingFiles) - 1; i >= 0; i-- {
		f := m.pendingFiles[i]
		if strings.HasPrefix(f.Mime, "image/") && f.URL != "" {
			return Part{Mime: f.Mime, URL: f.URL, Filename: f.Filename}, true
		}
	}
	if p := m.lastFilePart(); p != nil && strings.HasPrefix(p.Mime, "image/") {
		return *p, true
	}
	return Part{}, false
}

// renderITerm2ImageSized like renderITerm2Image but sets cell width/height.
func (m Model) renderITerm2ImageSized(p Part, widthCells, heightCells int) string {
	esc := m.renderITerm2Image(p)
	if !containsESC(esc) {
		return esc
	}
	const marker = "File=inline=1"
	i := strings.Index(esc, marker)
	if i < 0 {
		return esc
	}
	insert := marker
	if widthCells > 0 {
		insert += ";width=" + strconv.Itoa(widthCells)
	}
	if heightCells > 0 {
		insert += ";height=" + strconv.Itoa(heightCells)
	}
	return esc[:i] + insert + esc[i+len(marker):]
}

func containsESC(s string) bool {
	return strings.ContainsRune(s, 0x1b)
}

// autoEnableImagesIfCapable turns view.images on at startup when the terminal
// advertises iTerm2/WezTerm or Sixel.
func (m Model) autoEnableImagesIfCapable() Model {
	if isITerm2() || m.sixelCapability() {
		m.view.images = true
	}
	return m
}

// emitImagePartTTY reports whether p would produce a graphics escape (used
// by attach toasts). Actual drawing is graphicsAfterFrame in composeView.
func (m Model) emitImagePartTTY(p Part) bool {
	if !m.view.images || (!isITerm2() && !m.sixelCapability()) {
		return false
	}
	var esc string
	if isITerm2() {
		esc = m.renderITerm2ImageSized(p, 40, 12)
	} else {
		esc = m.renderSixelImage(p)
	}
	return containsESC(esc)
}
