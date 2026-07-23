package tui

// graphics_tty.go — how images work in this TUI (honest version).
//
// Inline terminal images do NOT work here:
//   • Canvas layers drop OSC/DCS
//   • Bubble Tea's renderer parses View as cells → ESC stripped → you see base64
//
// What works: on paste, write a temp file and open macOS Preview (or xdg-open).
// The TUI only shows [Image N] in the composer for sending to the daemon.
// Preview is brought frontmost via AppleScript — nothing is drawn inside the chat.

import (
	"bytes"
	"fmt"
	"image"
	"os"
	"os/exec"
	"runtime"
	"strings"

	tea "charm.land/bubbletea/v2"
)

type imagePreviewedMsg struct {
	path string
	w, h int
	bytes int
	err  error
}

// openImageExternallyCmd writes image bytes to a temp file and opens the OS viewer.
func openImageExternallyCmd(mime string, data []byte) tea.Cmd {
	return func() tea.Msg {
		if len(data) == 0 {
			return imagePreviewedMsg{err: errString("empty image")}
		}
		w, h := 0, 0
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			w, h = cfg.Width, cfg.Height
		}
		ext := ".png"
		switch {
		case strings.Contains(mime, "jpeg"), strings.Contains(mime, "jpg"):
			ext = ".jpg"
		case strings.Contains(mime, "gif"):
			ext = ".gif"
		case strings.Contains(mime, "webp"):
			ext = ".webp"
		}
		f, err := os.CreateTemp("", "opcode42-img-*"+ext)
		if err != nil {
			return imagePreviewedMsg{err: err}
		}
		path := f.Name()
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return imagePreviewedMsg{err: err}
		}
		_ = f.Close()

		var errOpen error
		switch runtime.GOOS {
		case "darwin":
			// Open + force frontmost in one script so the user need not ⌘Tab
			// (often remapped / reserved for window switchers).
			script := fmt.Sprintf(`tell application "Preview"
  activate
  open POSIX file %q
end tell
tell application "System Events" to set frontmost of process "Preview" to true
`, path)
			errOpen = exec.Command("osascript", "-e", script).Run()
			if errOpen != nil {
				// Fallback if System Events / Accessibility blocks frontmost.
				errOpen = exec.Command("open", "-a", "Preview", path).Run()
				if errOpen == nil {
					_ = exec.Command("osascript", "-e", `tell application "Preview" to activate`).Run()
				}
			}
		case "windows":
			errOpen = exec.Command("cmd", "/c", "start", "", path).Start()
		default:
			errOpen = exec.Command("xdg-open", path).Start()
		}
		if errOpen != nil {
			return imagePreviewedMsg{path: path, w: w, h: h, bytes: len(data), err: errOpen}
		}
		return imagePreviewedMsg{path: path, w: w, h: h, bytes: len(data)}
	}
}

func (m Model) autoEnableImagesIfCapable() Model { return m }

func (m Model) emitImagePartTTY(p Part) bool { return false }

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
