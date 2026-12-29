package serverv2

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A shift records where a folded rune or omitted whitespace shortened the
// search text. Edits use byte ranges in the original file.
type editShift struct {
	at    int
	bytes int
}

func foldEditRune(r rune) rune {
	switch r {
	case '‘', '’', '‚', '‛':
		return '\''
	case '“', '”', '„', '‟':
		return '"'
	case '‐', '‑', '‒', '–', '—', '―', '−':
		return '-'
	case '\u00a0', '\u202f', '\u205f', '\u3000':
		return ' '
	}
	if r >= '\u2002' && r <= '\u200a' {
		return ' '
	}
	return r
}

func foldEditText(text string, trimLines bool, shifts *[]editShift) string {
	var folded strings.Builder
	var removed int
	record := func(n int) {
		if n == 0 || shifts == nil {
			return
		}
		removed += n
		*shifts = append(*shifts, editShift{at: folded.Len(), bytes: removed})
	}
	for line := range strings.SplitAfterSeq(text, "\n") {
		body, ending := line, ""
		if trimLines && strings.HasSuffix(line, "\n") {
			body, ending = strings.TrimSuffix(line, "\n"), "\n"
			if strings.HasSuffix(body, "\r") {
				body, ending = strings.TrimSuffix(body, "\r"), "\r\n"
			}
		}
		trimmed := body
		if trimLines {
			trimmed = trimEditLine(body)
		}
		for _, r := range trimmed {
			n, _ := folded.WriteRune(foldEditRune(r))
			record(utf8.RuneLen(r) - n)
		}
		record(len(body) - len(trimmed))
		folded.WriteString(ending)
	}
	return folded.String()
}

func trimEditLine(line string) string {
	return strings.TrimRightFunc(line, func(r rune) bool {
		return r == '\ufeff' || (r != '\u0085' && unicode.IsSpace(r))
	})
}

type editMatchView struct {
	text, needle string
	wholeLines   bool
	sourceOffset func(int) int
}

func foldedEditView(source, old string, trimLines bool) editMatchView {
	var shifts []editShift
	view, needle := foldEditText(source, trimLines, &shifts), foldEditText(old, trimLines, nil)
	return editMatchView{view, needle, trimLines, func(offset int) int {
		i := sort.Search(len(shifts), func(i int) bool { return shifts[i].at > offset })
		if i != 0 {
			offset += shifts[i-1].bytes
		}
		return offset
	}}
}

func replaceFoldedEdit(path, source, old, replacement string, replaceAll, trimLines bool) (string, int, error) {
	return foldedEditView(source, old, trimLines).replace(path, source, replacement, replaceAll, nil)
}

func (match editMatchView) replace(path, source, replacement string, replaceAll bool,
	adjust func(string) (string, error)) (string, int, error) {
	forRegion := func(from, to int) (string, error) {
		if adjust != nil {
			return adjust(source[from:to])
		}
		return replacement, nil
	}
	view, needle, trimLines := match.text, match.needle, match.wholeLines
	hasNewline := strings.HasSuffix(needle, "\n")
	var out strings.Builder
	var count, previous, singleStart, singleEnd int
	for offset := 0; offset <= len(view); {
		index := strings.Index(view[offset:], needle)
		if index < 0 {
			break
		}
		start := offset + index
		end := start + len(needle)
		offset = start + 1
		if trimLines && (start > 0 && view[start-1] != '\n' ||
			start == len(view) && strings.HasSuffix(source, "\n") ||
			!hasNewline && end != len(view) && !strings.HasPrefix(view[end:], "\n") && !strings.HasPrefix(view[end:], "\r\n")) {
			nextLine := strings.IndexByte(view[start:], '\n')
			if nextLine < 0 {
				break
			}
			offset = start + nextLine + 1
			continue
		}
		offset = max(offset, end)
		count++
		if count > 1 && !replaceAll {
			continue
		}
		from, to := match.sourceOffset(start), match.sourceOffset(end)
		if trimLines {
			// The start of a whitespace-only line maps past the space that
			// was removed from the view. Include that space in the match.
			from = strings.LastIndexByte(source[:from], '\n') + 1
			if hasNewline && to > 0 && source[to-1] != '\n' {
				to = strings.LastIndexByte(source[:to], '\n') + 1
			}
		}
		if !replaceAll {
			singleStart, singleEnd = from, to
			continue
		}
		next, err := forRegion(from, to)
		if err != nil {
			return "", 0, err
		}
		if out.Len()+from-previous+len(next) > vcsPatchBudget {
			return "", 0, shellToolFault("Unable to edit %s: the result exceeds the edit size limit", path)
		}
		out.WriteString(source[previous:from])
		out.WriteString(next)
		previous = to
	}
	if count == 0 {
		return "", 0, nil
	}
	if !replaceAll {
		if count > 1 {
			return "", 0, ambiguousEdit(count)
		}
		next, err := forRegion(singleStart, singleEnd)
		if err != nil {
			return "", 0, err
		}
		if len(source)-(singleEnd-singleStart)+len(next) > vcsPatchBudget {
			return "", 0, shellToolFault("Unable to edit %s: the result exceeds the edit size limit", path)
		}
		return checkEditResult(path, source, source[:singleStart]+next+source[singleEnd:], count)
	}
	if out.Len()+len(source)-previous > vcsPatchBudget {
		return "", 0, shellToolFault("Unable to edit %s: the result exceeds the edit size limit", path)
	}
	out.WriteString(source[previous:])
	return checkEditResult(path, source, out.String(), count)
}
