package v2shell

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

const (
	maxResultBytes   = 64 << 20
	countOutputLimit = 16 << 20
)

// CaptureOutput renders the completed spool for a model notification. Large
// outputs are read only at their two ends. The spool's counters preserve the
// line range in the cut marker without rereading the omitted bytes.
func (p *Process) CaptureOutput(maxBytes, maxLines int) (string, bool, error) {
	if maxBytes <= 0 || maxBytes > maxResultBytes || maxLines <= 0 {
		return "", false, errors.New("invalid shell capture limits")
	}
	p.mu.Lock()
	info, recordedSize, recordedLines := p.info, p.outputSize, p.outputNewlines
	p.mu.Unlock()
	if info.Status == Running {
		return "", false, errors.New("shell capture requires a finished process")
	}
	file, size, err := p.openOutput()
	if err != nil {
		return "", false, err
	}
	defer func() { _ = file.Close() }()

	var whole []byte
	if size <= int64(maxBytes) {
		whole, err = readCaptureBytes(file, 0, int(size))
		if err != nil {
			return "", false, err
		}
		if captureLines(whole) <= int64(maxLines) {
			return captureText(whole), false, nil
		}
	}

	tailStart := max(0, size-int64(maxBytes/2))
	tailFrom := max(0, tailStart-(utf8.UTFMax-1))
	head, tail := whole, whole
	if whole == nil {
		head, err = readCaptureBytes(file, 0, int(min(size, int64((maxBytes+1)/2+utf8.UTFMax-1))))
		if err != nil {
			return "", false, err
		}
		tail, err = readCaptureBytes(file, tailFrom, int(size-tailFrom))
		if err != nil {
			return "", false, err
		}
	} else {
		tail = whole[tailFrom:]
	}
	newlines := recordedLines
	if size != recordedSize {
		// The retained file can be modified after the process exits. A limited
		// reread prevents stale line counters from labelling the cut.
		newlines = -1
		if whole != nil {
			newlines = int64(bytes.Count(whole, []byte{10}))
		} else if size <= countOutputLimit {
			newlines, err = countOutputNewlines(file, size)
			if err != nil {
				return "", false, err
			}
		}
	}
	total := newlines
	if total >= 0 && len(tail) > 0 && tail[len(tail)-1] != 10 {
		total++
	}

	headLimit := int(min(size, int64((maxBytes+1)/2)))
	keptHead := head[:captureHeadEnd(head, headLimit, maxLines/2+maxLines%2, int64(headLimit) == size, tailStart)]
	endStart := captureTailStart(tail, int(tailStart-tailFrom), maxLines/2)
	keptTail := tail[endStart:]
	tailCutsLine := len(keptTail) > 0 && tailFrom+int64(endStart) > 0 && (endStart == 0 || tail[endStart-1] != 10)
	cut := max(0, size-int64(len(keptHead))-int64(len(keptTail)))
	marker := captureCutNote(info.File, keptHead, keptTail, tailCutsLine, cut, total)
	parts := make([]string, 0, 3)
	for _, part := range []string{captureText(keptHead), marker, captureText(keptTail)} {
		if part != "" {
			if strings.HasSuffix(part, "\n") {
				part = strings.TrimSuffix(strings.TrimSuffix(part, "\n"), "\r")
			}
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n\n"), true, nil
}

func readCaptureBytes(file *os.File, offset int64, length int) ([]byte, error) {
	buf := make([]byte, length)
	_, err := file.ReadAt(buf, offset)
	if err != nil {
		return nil, fmt.Errorf("read retained shell result: %w", err)
	}
	return buf, nil
}

func countOutputNewlines(file *os.File, size int64) (int64, error) {
	reader := io.NewSectionReader(file, 0, size)
	buf := make([]byte, 64<<10)
	var lines int64
	for {
		n, err := reader.Read(buf)
		lines += int64(bytes.Count(buf[:n], []byte{10}))
		switch {
		case errors.Is(err, io.EOF):
			return lines, nil
		case err != nil:
			return 0, fmt.Errorf("count retained shell result lines: %w", err)
		}
	}
}

func captureText(data []byte) string {
	return strings.ToValidUTF8(string(data), "\uFFFD")
}

func captureLines(data []byte) int64 {
	count := int64(bytes.Count(data, []byte{10}))
	if len(data) > 0 && data[len(data)-1] != 10 {
		count++
	}
	return count
}

func captureCutNote(file string, head, tail []byte, tailCutsLine bool, cut, total int64) string {
	size := fmt.Sprintf("%d bytes", cut)
	switch {
	case cut == 1:
		size = "1 byte"
	case cut > 1<<20:
		size = fmt.Sprintf("%.1f MB", float64(cut)/(1<<20))
	case cut >= 1024:
		size = fmt.Sprintf("%d KB", (cut+512)/1024)
	}
	if total < 0 {
		return fmt.Sprintf("[%s cut; full output saved to %s]", size, file)
	}
	first := int64(bytes.Count(head, []byte{10})) + 1
	last := total - captureLines(tail)
	if tailCutsLine {
		last++
	}
	span := fmt.Sprintf("line %d", first)
	if first != last {
		span = fmt.Sprintf("lines %d-%d", first, last)
	}
	if (len(head) > 0 && head[len(head)-1] != 10) || tailCutsLine {
		span = "part of " + span
	}
	return fmt.Sprintf("[%s of %d cut (%s); full output saved to %s]", span, total, size, file)
}

// Prefer line breaks within each output budget, but preserve a partial line
// when breaking at a newline would discard more than half the allocation.
func captureHeadEnd(data []byte, limit, lines int, whole bool, tailStart int64) int {
	bound := min(limit, len(data))
	if bound == 0 {
		return 0
	}
	end := 0
	for range lines {
		behind := bytes.IndexByte(data[end:bound], 10)
		if behind >= 0 {
			end += behind + 1
			continue
		}
		if whole {
			return bound
		}
		newlineAfter := bound < len(data) && data[bound] == 10
		if newlineAfter && int64(bound)+1 < tailStart {
			return bound + 1
		}
		if end > bound/2 {
			return end
		}
		if data[bound-1] == 13 && newlineAfter {
			return bound - 1
		}
		if start, _, ok := captureSplitRune(data, bound); ok {
			return start
		}
		return bound
	}
	return end
}

func captureTailStart(data []byte, from, lines int) int {
	from = min(max(0, from), len(data))
	if lines == 0 || from >= len(data) {
		return len(data)
	}
	start := len(data)
	if data[len(data)-1] == 10 {
		start--
	}
	for range lines {
		previous := -1
		if start > 0 {
			previous = bytes.LastIndexByte(data[:start], 10)
		}
		if previous >= from-1 {
			start = previous
			continue
		}
		if from == 0 || data[from-1] == 10 {
			return from
		}
		if next := bytes.IndexByte(data[from:], 10) + 1; next > 0 && from+next < len(data) && next*2 < len(data)-from {
			return from + next
		}
		if _, end, ok := captureSplitRune(data, from); ok {
			return end
		}
		return from
	}
	return start + 1
}

func captureSplitRune(data []byte, cut int) (int, int, bool) {
	for start := cut - 1; start >= max(0, cut-(utf8.UTFMax-1)); start-- {
		if !utf8.RuneStart(data[start]) {
			continue
		}
		_, width := utf8.DecodeRune(data[start:])
		if start+width > cut {
			return start, start + width, true
		}
		break
	}
	return 0, 0, false
}
