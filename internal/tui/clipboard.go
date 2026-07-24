package tui

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// clipboardCopiedMsg is emitted after a copy attempt (no payload — best effort).
type clipboardCopiedMsg struct{}

// clipboardReadMsg is the result of a ctrl+v / prompt.paste clipboard read
// (plan 08f H2 / G.2). Mime is "text/plain" or an image/* type; Data is plain
// text for text/plain, or raw image bytes for images (base64-encoded into a
// data URL when attached).
type clipboardReadMsg struct {
	Mime string
	Data []byte
	Err  error
}

// pendingFile is a composer-side file attachment staged by clipboard image
// paste or MCP resource mention (opencode pasteAttachment / insertPart).
// Sent as a file part on the next submit. Source is optional ResourceSource /
// FileSource provenance (JSON), matching openapi FilePartInput.source.
type pendingFile struct {
	Filename string
	Mime     string
	URL      string          // data:<mime>;base64,<payload> or resource URI
	Source   json.RawMessage `json:"source,omitempty"`
}

// copyClipboardCmd copies text to the system clipboard via the OSC-52 escape
// sequence, written straight to the controlling terminal (/dev/tty) so it
// bypasses Bubble Tea's renderer instead of corrupting a frame. OSC-52 works
// over SSH and needs no platform clipboard binary; terminals that don't support
// it simply ignore the sequence. Failure (no tty) is a silent no-op.
//
// enabled gates the actual write (plan 08f H11 / G.13): callers pass
// m.osc52Enabled, which defaults to on locally / off over SSH and can be
// forced off by --no-osc52 or toggled from the command palette. The msg is
// still emitted when disabled so callers' "copied" status/UI feedback is
// unaffected — only the escape-sequence write is skipped.
func copyClipboardCmd(text string, enabled bool) tea.Cmd {
	return func() tea.Msg {
		if osc52WriteWouldHappen(enabled) {
			if f, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0); err == nil {
				_, _ = f.WriteString(ansi.SetSystemClipboard(text))
				_ = f.Close()
			}
		}
		return clipboardCopiedMsg{}
	}
}

// osc52WriteWouldHappen reports whether copyClipboardCmd would attempt the
// OSC 52 tty write for the given enabled state. Split out as a pure helper
// so tests can assert the gating decision without needing a real /dev/tty
// (plan 08f H11 / G.13).
func osc52WriteWouldHappen(enabled bool) bool {
	return enabled
}

// defaultOsc52WriteEnabled reports the environment-based OSC 52 default: off
// when running over SSH (SSH_CONNECTION or SSH_TTY set — the escape would
// leak to the remote host's terminal rather than the user's local clipboard),
// on otherwise (plan 08f H11 / G.13).
func defaultOsc52WriteEnabled() bool {
	return os.Getenv("SSH_CONNECTION") == "" && os.Getenv("SSH_TTY") == ""
}

// readClipboardCmd reads the system clipboard (plan 08f H2). Mirrors
// opencode packages/tui/src/clipboard.ts:29-74: try a platform image
// clipboard first, then fall back to text. Empty clipboard → Err set.
func readClipboardCmd() tea.Cmd {
	return func() tea.Msg {
		if mime, data, ok := readClipboardImage(); ok {
			return clipboardReadMsg{Mime: mime, Data: data}
		}
		text, err := readClipboardText()
		if err != nil {
			return clipboardReadMsg{Err: err}
		}
		if text == "" {
			return clipboardReadMsg{Err: errClipboardEmpty}
		}
		return clipboardReadMsg{Mime: "text/plain", Data: []byte(text)}
	}
}

var errClipboardEmpty = errString("clipboard empty")

type errString string

func (e errString) Error() string { return string(e) }

func readClipboardText() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("pbpaste").Output()
		return string(out), err
	case "linux":
		if out, err := exec.Command("wl-paste", "-n").Output(); err == nil {
			return string(out), nil
		}
		if out, err := exec.Command("xclip", "-selection", "clipboard", "-o").Output(); err == nil {
			return string(out), nil
		}
		out, err := exec.Command("xsel", "--clipboard", "--output").Output()
		return string(out), err
	case "windows":
		out, err := exec.Command("powershell.exe", "-NonInteractive", "-NoProfile", "-Command", "Get-Clipboard").Output()
		return strings.TrimRight(string(out), "\r\n"), err
	default:
		return "", errString("clipboard read unsupported on " + runtime.GOOS)
	}
}

// readClipboardImage returns PNG bytes when the clipboard holds an image.
// Best-effort; failures fall through to text. Darwin uses osascript «class PNGf»
// (and TIFF→PNG fallback); Linux tries wl-paste / xclip image/png.
func readClipboardImage() (mime string, data []byte, ok bool) {
	switch runtime.GOOS {
	case "darwin":
		return readClipboardImageDarwin()
	case "linux":
		if out, err := exec.Command("wl-paste", "-t", "image/png").Output(); err == nil && len(out) > 0 {
			return "image/png", out, true
		}
		if out, err := exec.Command("xclip", "-selection", "clipboard", "-t", "image/png", "-o").Output(); err == nil && len(out) > 0 {
			return "image/png", out, true
		}
	}
	return "", nil, false
}

func readClipboardImageDarwin() (mime string, data []byte, ok bool) {
	tmp, err := os.CreateTemp("", "opcode42-clipboard-*.png")
	if err != nil {
		return "", nil, false
	}
	path := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(path) }()

	// Prefer PNGf; fall back to TIFF (screenshots sometimes only expose TIFF).
	// Use «class …» — the string form "PNGf" is less reliable across macOS versions.
	script := `
set outPath to "` + path + `"
set imageData to missing value
try
  set imageData to the clipboard as «class PNGf»
on error
  try
    set imageData to the clipboard as «class TIFF»
  end try
end try
if imageData is missing value then error "no image on clipboard"
set fileRef to open for access POSIX file outPath with write permission
set eof fileRef to 0
write imageData to fileRef
close access fileRef
`
	if err := exec.Command("osascript", "-e", script).Run(); err != nil {
		return "", nil, false
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return "", nil, false
	}
	pngMagic := []byte{0x89, 0x50, 0x4e, 0x47}
	if bytes.HasPrefix(b, pngMagic) {
		return "image/png", b, true
	}
	// TIFF (and other) clipboard payloads: convert via sips so we never
	// label non-PNG bytes as image/png.
	pngPath := path + ".png"
	if err := exec.Command("sips", "-s", "format", "png", path, "--out", pngPath).Run(); err != nil {
		return "", nil, false
	}
	defer func() { _ = os.Remove(pngPath) }()
	b, err = os.ReadFile(pngPath)
	if err != nil || !bytes.HasPrefix(b, pngMagic) {
		return "", nil, false
	}
	return "image/png", b, true
}

// dataURL builds a data:<mime>;base64,<payload> URL for a pending file part.
func dataURL(mime string, raw []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw)
}
