package tui

// graphics_tty.go — plan 08i: emit iTerm/Sixel escapes outside the canvas.
//
// The v2 canvas compositor parses layer strings into cells and DROPS OSC/DCS
// sequences (verified: `\x1b]1337;…` disappears from Canvas.Render()). So
// inline FilePart rendering through bodyLines → Layer can never show pixels.
//
// Workaround for dogfood: write graphics escapes straight to /dev/tty (same
// pattern as OSC 52 clipboard writes). Positioning is imperfect (terminal
// places the image at the current cursor), but the user actually sees pixels.
// Prefer peek/lightbox attach for deliberate viewing.

import (
	"os"
)

// emitGraphicTTY writes a raw graphics escape to the controlling terminal.
// Best-effort; failures are silent (no tty, permission, etc.).
func emitGraphicTTY(escape string) {
	if escape == "" {
		return
	}
	f, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	_, _ = f.WriteString("\r\n" + escape + "\r\n")
	_ = f.Close()
}

// emitImagePartTTY renders p to the tty when images are on and a capability
// exists. Returns true when an escape was emitted.
func (m Model) emitImagePartTTY(p Part) bool {
	if !m.view.images {
		return false
	}
	var esc string
	switch {
	case isITerm2():
		esc = m.renderITerm2Image(p)
	case m.sixelCapability():
		esc = m.renderSixelImage(p)
	default:
		return false
	}
	// Placeholders contain no ESC — don't spam tty with text.
	if !containsESC(esc) {
		return false
	}
	emitGraphicTTY(esc)
	return true
}

func containsESC(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			return true
		}
	}
	return false
}

// autoEnableImagesIfCapable turns view.images on at startup when the terminal
// advertises iTerm2/WezTerm or Sixel — otherwise the canvas-stripped path made
// "images: on" feel like a no-op after ctrl+x i.
func (m Model) autoEnableImagesIfCapable() Model {
	if isITerm2() || m.sixelCapability() {
		m.view.images = true
	}
	return m
}
