package tui

import (
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/rotemmiz/opcode42/internal/tui/theme"
)

// Side-by-side (split) diff rendering — mirrors opencode's <diff view="split">
// (routes/session/index.tsx:2330-2348 defaults to split when width > 120;
// diff-viewer.tsx MIN_SPLIT_WIDTH=100 for the patch pane).

const (
	// diffSplitMinPane is the minimum patch-pane width for side-by-side
	// (opencode diff-viewer.tsx MIN_SPLIT_WIDTH).
	diffSplitMinPane = 100
	// diffSplitMinStream is the stream/content width threshold for inline
	// chat diffs (opencode Edit view: ctx.width > 120).
	diffSplitMinStream = 120
	// splitMinNumberWidth is the minimum line-number width in either half.
	splitMinNumberWidth = 4
	// splitSep is the column between left and right panes.
	splitSep = "│"
)

// splitRow is one visual row of a side-by-side diff.
type splitRow struct {
	hunk     bool   // full-width hunk header
	hunkText string // when hunk
	oldNum   int    // 0 = blank
	newNum   int
	oldText  string // code without leading +/-
	newText  string
	oldKind  diffLineKind // removed/context (blank right uses context bg)
	newKind  diffLineKind // added/context
}

// preferSplit reports whether width is enough for a side-by-side layout.
func preferSplit(width int, forceUnified bool) bool {
	if forceUnified {
		return false
	}
	return width >= diffSplitMinPane
}

// preferSplitStream is the inline-chat threshold (opencode width > 120).
func preferSplitStream(width int) bool {
	return width > diffSplitMinStream
}

// unifiedToSplit converts a unified patch into side-by-side rows, pairing
// removed/added lines within a hunk (classic side-by-side). Meta lines
// (diff/index/---/+++) are dropped; @@ headers span both columns.
func unifiedToSplit(patch string) []splitRow {
	patch = strings.TrimRight(patch, "\n")
	if patch == "" {
		return nil
	}
	var out []splitRow
	var pending []struct {
		num  int
		text string
	}
	oldLine, newLine := 0, 0

	flushPending := func() {
		for _, r := range pending {
			out = append(out, splitRow{
				oldNum: r.num, oldText: r.text, oldKind: diffLineRemoved,
				newKind: diffLineContext,
			})
		}
		pending = nil
	}

	for _, line := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "@@"):
			flushPending()
			if sub := hunkRe.FindStringSubmatch(line); sub != nil {
				o, _ := strconv.Atoi(sub[1])
				n, _ := strconv.Atoi(sub[2])
				oldLine, newLine = o-1, n-1
			}
			out = append(out, splitRow{hunk: true, hunkText: line})

		case strings.HasPrefix(line, "diff "), strings.HasPrefix(line, "index "),
			strings.HasPrefix(line, "---"), strings.HasPrefix(line, "+++"):
			// Drop file meta — the reviewer/inline title already names the file.

		case strings.HasPrefix(line, "-"):
			oldLine++
			pending = append(pending, struct {
				num  int
				text string
			}{oldLine, line[1:]})

		case strings.HasPrefix(line, "+"):
			newLine++
			text := line[1:]
			if len(pending) > 0 {
				r := pending[0]
				pending = pending[1:]
				out = append(out, splitRow{
					oldNum: r.num, oldText: r.text, oldKind: diffLineRemoved,
					newNum: newLine, newText: text, newKind: diffLineAdded,
				})
			} else {
				out = append(out, splitRow{
					newNum: newLine, newText: text, newKind: diffLineAdded,
					oldKind: diffLineContext,
				})
			}

		default: // context (leading space or bare)
			flushPending()
			oldLine++
			newLine++
			text := line
			if strings.HasPrefix(line, " ") {
				text = line[1:]
			}
			out = append(out, splitRow{
				oldNum: oldLine, oldText: text, oldKind: diffLineContext,
				newNum: newLine, newText: text, newKind: diffLineContext,
			})
		}
	}
	flushPending()
	return out
}

// firstChangeOffset returns the index of the first added/removed line in a
// unified patch (0-based into strings.Split(patch)). Prefers real +/- over the
// @@ hunk header so the viewport lands on the change, not preceding context.
// Falls back to the first @@ when the patch has no +/- lines.
func firstChangeOffset(patch string) int {
	lines := strings.Split(strings.TrimRight(patch, "\n"), "\n")
	hunk := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "@@") && hunk < 0 {
			hunk = i
			continue
		}
		if (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")) &&
			!strings.HasPrefix(line, "+++") && !strings.HasPrefix(line, "---") {
			return i
		}
	}
	if hunk >= 0 {
		return hunk
	}
	return 0
}

// firstSplitChangeOffset returns the index of the first removed/added row in a
// split-row list (skipping hunk headers so the change itself is top-aligned).
func firstSplitChangeOffset(rows []splitRow) int {
	hunk := -1
	for i, r := range rows {
		if r.hunk && hunk < 0 {
			hunk = i
			continue
		}
		if r.oldKind == diffLineRemoved || r.newKind == diffLineAdded {
			return i
		}
	}
	if hunk >= 0 {
		return hunk
	}
	return 0
}

// renderSplitDiff renders a unified patch as a side-by-side panel filling width.
func renderSplitDiff(patch, filename string, p theme.Palette, width int) string {
	rows := unifiedToSplit(patch)
	if len(rows) == 0 || width < 20 {
		return renderUnifiedDiff(patch, filename, p, width)
	}
	return renderSplitRows(rows, filename, p, width)
}

// renderSplitRows paints pre-parsed split rows at the given width.
func renderSplitRows(rows []splitRow, filename string, p theme.Palette, width int) string {
	if len(rows) == 0 {
		return ""
	}
	layout := newSplitLayout(rows, width)
	if layout.left < 10 || layout.right < 10 {
		return renderUnifiedDiff(rebuildUnifiedFromSplit(rows), filename, p, width)
	}

	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, layout.renderRow(row, filename, p))
	}
	return strings.Join(out, "\n")
}

type splitLayout struct {
	left, right, numberWidth int
}

func newSplitLayout(rows []splitRow, width int) splitLayout {
	// The separator takes one cell. The right half gets any extra column.
	left := (width - 1) / 2
	right := width - 1 - left
	largest := 0
	for _, row := range rows {
		largest = max(largest, row.oldNum, row.newNum)
	}
	// Use the same gutter throughout the patch, including when the reviewer
	// scrolls. Leave room for the gutter space, sign and at least one code cell.
	numberWidth := min(max(splitMinNumberWidth, len(strconv.Itoa(largest))), left-3)
	return splitLayout{left: left, right: right, numberWidth: numberWidth}
}

func (layout splitLayout) renderRow(row splitRow, filename string, p theme.Palette) string {
	if row.hunk {
		width := layout.left + 1 + layout.right
		header := lipgloss.NewStyle().Foreground(p.Diff.HunkHeader).Background(p.Diff.ContextBg).
			Render(truncate(row.hunkText, width))
		return padRow(header, width, p.Diff.ContextBg)
	}
	left := renderSplitHalf(p, row.oldNum, row.oldText, row.oldKind, layout.left, layout.numberWidth, filename)
	right := renderSplitHalf(p, row.newNum, row.newText, row.newKind, layout.right, layout.numberWidth, filename)
	sep := lipgloss.NewStyle().Foreground(p.BorderSoft).Background(p.Diff.ContextBg).Render(splitSep)
	return left + sep + right
}

// renderSplitHalf paints one side: "NNNN ±code…" padded to width.
func renderSplitHalf(p theme.Palette, num int, text string, kind diffLineKind, width, numberWidth int, filename string) string {
	var bg, signFg theme.Color
	sign := " "
	switch kind {
	case diffLineAdded:
		bg, signFg, sign = p.Diff.AddedBg, p.Diff.HighlightAdded, "+"
	case diffLineRemoved:
		bg, signFg, sign = p.Diff.RemovedBg, p.Diff.HighlightRemoved, "-"
	default:
		bg, signFg = p.Diff.ContextBg, p.FgDim
	}

	numStr := ""
	if num > 0 {
		numStr = truncate(strconv.Itoa(num), numberWidth)
	}
	gutter := lipgloss.NewStyle().Foreground(p.Diff.LineNumber).Background(bg).
		Render(padLeft(numStr, numberWidth) + " ")
	signCell := lipgloss.NewStyle().Foreground(signFg).Background(bg).Render(sign)

	codeWidth := width - numberWidth - 2
	text = strings.ReplaceAll(text, "\t", "    ")
	code := highlightCodeBg(truncate(text, codeWidth), filename, p, bg)
	// Some syntax tokens carry a lexer-added newline even for a single
	// input line. Keep the related ANSI styling and fit the result to one row.
	code = strings.ReplaceAll(code, "\n", "")
	return gutter + signCell + padRow(ansi.Truncate(code, codeWidth, ""), codeWidth, bg)
}

// rebuildUnifiedFromSplit is a last-resort fallback when the pane is too
// narrow for split halves — reconstructs a rough unified patch.
func rebuildUnifiedFromSplit(rows []splitRow) string {
	var b strings.Builder
	for _, r := range rows {
		if r.hunk {
			b.WriteString(r.hunkText)
			b.WriteByte('\n')
			continue
		}
		if r.oldKind == diffLineRemoved && r.newKind == diffLineAdded {
			b.WriteByte('-')
			b.WriteString(r.oldText)
			b.WriteByte('\n')
			b.WriteByte('+')
			b.WriteString(r.newText)
			b.WriteByte('\n')
			continue
		}
		if r.oldKind == diffLineRemoved {
			b.WriteByte('-')
			b.WriteString(r.oldText)
			b.WriteByte('\n')
			continue
		}
		if r.newKind == diffLineAdded {
			b.WriteByte('+')
			b.WriteString(r.newText)
			b.WriteByte('\n')
			continue
		}
		b.WriteByte(' ')
		b.WriteString(r.oldText)
		b.WriteByte('\n')
	}
	return b.String()
}
