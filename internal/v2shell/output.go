package v2shell

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"unicode/utf8"
)

// Output is a byte-cursor page of combined shell output.
type Output struct {
	Output    string `json:"output"`
	Cursor    int64  `json:"cursor"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated"`
}

// ReadOutput reads from the given byte cursor. A partial UTF-8 rune is never
// split between pages. Size is the retained file size when the page was read.
func (p *Process) ReadOutput(cursor, limit int64) (Output, error) {
	if cursor < 0 || limit < 0 {
		return Output{}, errors.New("shell output cursor and limit must be non-negative")
	}
	file, err := p.manager.output.OpenFile(p.path, outputReadFlags, 0)
	if err != nil {
		return Output{}, fmt.Errorf("open retained shell output: %w", err)
	}
	defer func() { _ = file.Close() }()
	stat, err := file.Stat()
	if err != nil {
		return Output{}, fmt.Errorf("stat retained shell output: %w", err)
	}
	if !os.SameFile(stat, p.original) || !stat.Mode().IsRegular() {
		return Output{}, errors.New("retained shell output file changed")
	}
	page := Output{Cursor: min(cursor, stat.Size()), Size: stat.Size()}
	count := min(limit, page.Size-page.Cursor)
	if count == 0 {
		return page, nil
	}
	countWithTail := count + min(int64(utf8.UTFMax-1), page.Size-page.Cursor-count)
	if countWithTail > math.MaxInt {
		return Output{}, errors.New("shell output page is too large")
	}
	buf := make([]byte, int(countWithTail))
	n, err := file.ReadAt(buf, page.Cursor)
	if err != nil && !errors.Is(err, io.EOF) {
		return Output{}, fmt.Errorf("read retained shell output: %w", err)
	}
	buf = buf[:n]
	p.mu.Lock()
	running := p.info.Status == Running
	p.mu.Unlock()
	first, end := utf8Range(buf, min(int(count), n), running)
	page.Cursor += int64(end)
	page.Output = strings.ToValidUTF8(string(buf[first:end]), "\uFFFD")
	return page, nil
}

func utf8Range(buf []byte, count int, running bool) (int, int) {
	start := 0
	for start < len(buf) && !utf8.RuneStart(buf[start]) {
		start++
	}
	if start >= count {
		return start, start
	}
	end := count
	for end < len(buf) && end > start && !utf8.RuneStart(buf[end]) {
		end--
	}
	if end == start && utf8.FullRune(buf[start:]) {
		// A page beginning at a rune must make forward progress even if the
		// requested limit is smaller than that rune.
		_, width := utf8.DecodeRune(buf[start:])
		end = start + width
	}
	if running && end == len(buf) {
		last := end - 1
		for last > start && !utf8.RuneStart(buf[last]) {
			last--
		}
		if !utf8.FullRune(buf[last:end]) {
			end = last
		}
	}
	return start, end
}
