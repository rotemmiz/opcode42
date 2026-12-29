package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestPaletteBordersStayAtFixedCellsOverWideGlyphs(t *testing.T) {
	for _, width := range []int{80, 140} {
		t.Run(humanInt(width), func(t *testing.T) {
			m := NewV2(Config{SessionID: "ses_fixture"})
			m.screen, m.modal = ScreenSession, modalPalette
			m.width, m.height = width, 32

			// Place wide graphemes immediately before the overlay on every
			// transcript row, as in the screenshot where an emoji pixel shifts
			// both modal borders and the sidebar on just one row.
			row := m.styles.Base.Render("汉👩‍💻✅ text")
			m.bodyLines = make([]string, m.height)
			for i := range m.bodyLines {
				m.bodyLines[i] = row
			}
			panel := m.buildModalPanel().panel
			x, y, ok := centeredCardPos(m.width, m.height, panel)
			if !ok {
				t.Fatal("palette should fit in the test viewport")
			}
			right := x + lipgloss.Width(panel) - 1
			frame := strings.Split(m.composeView(), "\n")
			for i := 1; i < lipgloss.Height(panel)-1; i++ {
				line := frame[y+i]
				for _, col := range []int{x, right} {
					if got := ansi.Strip(ansi.Cut(line, col, col+1)); got != "│" {
						t.Errorf("row %d column %d has %q, want vertical border", y+i, col, got)
					}
				}
				if got := ansi.StringWidth(line); got != width {
					t.Errorf("row %d occupies %d cells, want %d", y+i, got, width)
				}
			}
		})
	}
}

func TestSessionModalLongLabelsFitAndKeepHitTargets(t *testing.T) {
	for _, width := range []int{42, 140} {
		t.Run(humanInt(width), func(t *testing.T) {
			m := NewV2(Config{})
			m.width, m.height = width, 24
			m.modal = modalSessions
			m.store.sessions = []Session{
				{ID: "ses_first", Title: "plain label"},
				{ID: "ses_second", Title: strings.Repeat("漢👩‍💻", 40) + "\nmore"},
			}

			for selected := range m.store.sessions {
				m.modalSel = selected
				build := m.buildModalPanel()
				lines := strings.Split(build.panel, "\n")
				if len(lines) != 11 {
					t.Errorf("two session rows produced a %d-row card, want 11", len(lines))
				}
				panelWidth := ansi.StringWidth(lines[0])
				if panelWidth > width {
					t.Errorf("modal width %d exceeds terminal width %d", panelWidth, width)
				}
				for i, row := range lines {
					if got := ansi.StringWidth(row); got != panelWidth {
						t.Errorf("row %d occupies %d cells, want %d", i, got, panelWidth)
					}
				}
				x, y, ok := centeredCardPos(m.width, m.height, build.panel)
				if !ok {
					t.Fatal("session picker should fit in the test viewport")
				}
				for want, label := range []string{"漢", "plain label"} {
					line := 2 + build.rowFirstLine + want
					if !strings.Contains(ansi.Strip(lines[line]), label) {
						t.Errorf("row %d does not contain %q", line, label)
					}
					if got, ok := m.modalRowAtY(x+3, y+line); !ok || got != want {
						t.Errorf("click at visible row %d selected %d (ok=%v)", want, got, ok)
					}
				}
			}
		})
	}
}

func TestSplitPatchRowsKeepSeparatorAtTheSameCell(t *testing.T) {
	patch := "@@ -10001,4 +10001,4 @@\n" +
		"   readonly expiresAt: number // epoch ms\n" +
		"-const TTL_MS = 1000 * 60 * 30 // 30 minutes\n" +
		"+const TTL_MS = 2000 * 60 * 30 // 30 minutes\n" +
		" \tconst store = new Map<string, Session>()\n" +
		"-const label = \"" + strings.Repeat("漢👩‍💻", 40) + "\"\n" +
		"+const label = \"🧑🏾‍💻\"\n"
	rows := unifiedToSplit(patch)
	p := NewV2(Config{}).styles.P

	for _, width := range []int{23, 100, 101, 140} {
		t.Run(humanInt(width), func(t *testing.T) {
			got := strings.Split(renderSplitRows(rows, "src/auth.ts", p, width), "\n")
			if len(got) != len(rows) {
				t.Errorf("rendered %d lines for %d patch rows", len(got), len(rows))
			}
			separator := (width - 1) / 2
			for i, line := range got {
				if size := ansi.StringWidth(line); size != width {
					t.Errorf("row %d occupies %d cells, want %d: %q", i, size, width, ansi.Strip(line))
				}
				if i != 0 {
					if s := ansi.Strip(ansi.Cut(line, separator, separator+1)); s != splitSep {
						t.Errorf("row %d separator at cell %d is %q: %q", i, separator, s, ansi.Strip(line))
					}
				}
			}
		})
	}
}

func TestPatchReviewerKeepsBothHalvesOfHighlightedComments(t *testing.T) {
	m := NewV2(Config{})
	m.diff.files = []SnapshotFileDiff{{
		File:  "src/auth.ts",
		Patch: "@@ -9999,2 +9999,2 @@\n context\n readonly expiresAt: number // epoch ms\n",
	}}
	m.diff.scroll = 3 // the first context row follows the filename, blank and hunk header
	const width = 120
	lines := strings.Split(m.diffPatchPane(width, 2), "\n")
	separator := (width - 1) / 2
	for i, line := range lines {
		left := ansi.Strip(ansi.Cut(line, 0, separator))
		right := ansi.Strip(ansi.Cut(line, separator+1, width))
		if strings.TrimRight(left, " ") != strings.TrimRight(right, " ") {
			t.Errorf("row %d has mismatched halves: left %q, right %q", i, left, right)
		}
	}
	if got := strings.Count(ansi.Strip(lines[1]), "epoch ms"); got != 2 {
		t.Errorf("want comment on both sides, found %d in %q", got, ansi.Strip(lines[1]))
	}
}
