package serverv2

import (
	"sort"
	"strings"
)

// Mixed endings need line alignment only inside a matched region. Bound
// the total alignment work for a single edit, including replaceAll.
const editAlignmentCells = 4 << 20

func replaceMixedEdit(path, source, old, replacement string, replaceAll bool) (string, int, error) {
	const crlf = "\r\n"
	removed := make([]int, 0, strings.Count(source, crlf))
	for offset := 0; offset < len(source); {
		index := strings.Index(source[offset:], crlf)
		if index < 0 {
			break
		}
		offset += index
		removed = append(removed, offset-len(removed))
		offset += len(crlf)
	}
	projected := strings.ReplaceAll(source, crlf, "\n")
	sourceOffset := func(offset int) int {
		return offset + sort.SearchInts(removed, offset)
	}
	fileEnding := dominantEditEnding(len(removed), strings.Count(projected, "\n"), "\n")
	budget := editAlignmentCells
	adjust := func(region string) (string, error) {
		return preserveEditEndings(path, region, replacement, fileEnding, &budget)
	}

	if strings.Contains(projected, old) {
		match := editMatchView{text: projected, needle: old, sourceOffset: sourceOffset}
		return match.replace(path, source, replacement, replaceAll, adjust)
	}
	for _, trimLines := range []bool{false, true} {
		match := foldedEditView(projected, old, trimLines)
		projectedOffset := match.sourceOffset
		match.sourceOffset = func(offset int) int { return sourceOffset(projectedOffset(offset)) }
		if content, count, err := match.replace(path, source, replacement, replaceAll, adjust); count != 0 || err != nil {
			return content, count, err
		}
	}
	return "", 0, missingEdit(path)
}

func dominantEditEnding(crlfCount, newlineCount int, fallback string) string {
	lfCount := newlineCount - crlfCount
	switch {
	case crlfCount > lfCount:
		return "\r\n"
	case crlfCount < lfCount:
		return "\n"
	default:
		return fallback
	}
}

func preserveEditEndings(path, region, replacement, fileEnding string, budget *int) (string, error) {
	if !strings.Contains(replacement, "\n") {
		return replacement, nil
	}
	crlfCount, newlineCount := strings.Count(region, "\r\n"), strings.Count(region, "\n")
	fallback := dominantEditEnding(crlfCount, newlineCount, fileEnding)
	if crlfCount == 0 || crlfCount == newlineCount {
		return strings.ReplaceAll(replacement, "\n", fallback), nil
	}
	width := strings.Count(replacement, "\n") + 1
	if newlineCount+1 > *budget/width {
		if content, ok := preserveSingleLineChange(region, replacement); ok {
			return content, nil
		}
		return "", shellToolFault("Unable to edit %s: line-ending alignment exceeds the edit size limit. Split the edit into smaller sections.", path)
	}
	*budget -= (newlineCount + 1) * width
	before, after := strings.Split(region, "\n"), strings.Split(replacement, "\n")
	beforeKeys, afterKeys := make([]string, len(before)), make([]string, len(after))
	for i, line := range before {
		beforeKeys[i] = editLineKey(line)
	}
	for i, line := range after {
		afterKeys[i] = editLineKey(line)
	}

	// Keep the optimal path with one score row and one byte per cell.
	// At equal scores, dropping an old line first matches the stock tool.
	const (
		dropOld = iota
		insertNew
		keepLine
	)
	steps, scores := make([]byte, len(before)*width), make([]int, width+1)
	for i := len(before) - 1; i >= 0; i-- {
		diagonal := 0
		for j := width - 1; j >= 0; j-- {
			below := scores[j]
			switch {
			case beforeKeys[i] == afterKeys[j]:
				scores[j], steps[i*width+j] = diagonal+1, keepLine
			case below < scores[j+1]:
				scores[j], steps[i*width+j] = scores[j+1], insertNew
			}
			diagonal = below
		}
	}

	var out strings.Builder
	writeLine := func(line, replaced int) {
		out.WriteString(after[line])
		if line == len(after)-1 {
			return
		}
		ending := fallback
		if replaced < len(before)-1 {
			ending = "\n"
			if strings.HasSuffix(before[replaced], "\r") {
				ending = "\r\n"
			}
		}
		out.WriteString(ending)
	}
	oldStart, newStart := 0, 0
	writeGap := func(oldEnd, newEnd int) {
		for line := newStart; line < newEnd; line++ {
			replaced := oldStart + line - newStart
			if replaced >= oldEnd {
				replaced = len(before)
			}
			writeLine(line, replaced)
		}
	}
	for i, j := 0, 0; i < len(before) && j < len(after); {
		switch steps[i*width+j] {
		case keepLine:
			writeGap(i, j)
			writeLine(j, i)
			i, j = i+1, j+1
			oldStart, newStart = i, j
		case dropOld:
			i++
		case insertNew:
			j++
		}
	}
	writeGap(len(before), len(after))
	return out.String(), nil
}

func editLineKey(line string) string {
	return strings.Map(foldEditRune, trimEditLine(line))
}

// An equal prefix is kept by the normal alignment. If neither value on the
// changed line occurs in the equal suffix, no match can cross the change.
func preserveSingleLineChange(before, after string) (string, bool) {
	var out strings.Builder
	var changed bool
	var oldKey, newKey string
	for {
		oldLine, oldRest, oldBreak := strings.Cut(before, "\n")
		newLine, newRest, newBreak := strings.Cut(after, "\n")
		from, to := editLineKey(oldLine), editLineKey(newLine)
		if oldBreak != newBreak || changed && (from != to || from == oldKey || from == newKey) {
			return "", false
		}
		if from != to {
			changed, oldKey, newKey = true, from, to
		}
		out.WriteString(newLine)
		if !newBreak {
			return out.String(), true
		}
		if strings.HasSuffix(oldLine, "\r") {
			out.WriteByte('\r')
		}
		out.WriteByte('\n')
		before, after = oldRest, newRest
	}
}
