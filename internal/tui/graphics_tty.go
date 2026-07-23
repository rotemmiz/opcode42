package tui

// graphics_tty.go — image display honesty for the canvas TUI.
//
// Inline terminal images (iTerm OSC / Sixel) do not work on the Bubble Tea
// canvas path: layers keep SGR only, and cursedRenderer turns ESC payloads
// into visible base64. We therefore never emit graphics escapes into View.
//
// What works: paste/clipboard stages image FileParts for the daemon; the
// stream and peek show placeholders only (no OS Preview / no in-TUI pixels).

import (
	"strings"
)

func (m Model) autoEnableImagesIfCapable() Model { return m }

func (m Model) emitImagePartTTY(_ Part) bool { return false }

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
