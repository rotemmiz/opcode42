package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func TestUnifiedToSplit_PairsChanges(t *testing.T) {
	patch := "@@ -1,3 +1,3 @@\n context\n-old\n+new\n trail\n"
	rows := unifiedToSplit(patch)
	if len(rows) < 3 {
		t.Fatalf("got %d rows, want ≥3", len(rows))
	}
	if !rows[0].hunk {
		t.Fatal("first row should be hunk header")
	}
	// Find the paired change row.
	found := false
	for _, r := range rows {
		if r.oldKind == diffLineRemoved && r.newKind == diffLineAdded &&
			r.oldText == "old" && r.newText == "new" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected paired old/new row, got %+v", rows)
	}
}

func TestFirstChangeOffset_SkipsMeta(t *testing.T) {
	patch := "diff --git a/f b/f\n--- a/f\n+++ b/f\n@@ -1 +1 @@\n-a\n+b\n"
	// Prefer the first +/- (index 4: "-a"), not the @@ hunk header.
	if got := firstChangeOffset(patch); got != 4 {
		t.Fatalf("firstChangeOffset = %d, want 4 (-a line)", got)
	}
}

func TestDiffScrollToFirstChange(t *testing.T) {
	m := withDiffModel(t, "opcode42-dark")
	m.diff.unified = true
	m.diff.scroll = 0
	m = m.diffScrollToFirstChange()
	// Patch: @@, context_a, context_b, -removed, +added, context_c
	// First +/- is -removed at patch index 3 → scroll = 2 (hdr+blank) + 3 = 5.
	if m.diff.scroll != 5 {
		t.Fatalf("scroll = %d, want 5 (first +/- after header)", m.diff.scroll)
	}
	plain := stripANSI(m.diffPatchPane(80, 10))
	first := strings.Split(plain, "\n")[0]
	if !strings.Contains(first, "removed_line") {
		t.Fatalf("viewport top should be the first change, got %q", first)
	}
}

func TestDiffPatchPane_SplitHasBothColumns(t *testing.T) {
	m := withDiffModel(t, "opcode42-dark")
	m.diff.unified = false
	m.width = 120
	plain := stripANSI(m.diffPatchPane(120, 20))
	if !strings.Contains(plain, "│") {
		t.Fatalf("split pane should contain a column separator, got:\n%s", plain)
	}
	if !strings.Contains(plain, "added_line") || !strings.Contains(plain, "removed_line") {
		t.Fatalf("split pane missing change text:\n%s", plain)
	}
}

func TestDiffTreeMouse_SelectsFile(t *testing.T) {
	m := withDiff()
	m.width, m.height = 120, 40
	m.diff.showTree = true
	m.diff.sel = 0

	// Motion must NOT change the selection (click-only).
	moved, _ := step(t, m, tea.MouseMotionMsg{X: 2, Y: 2})
	if moved.diff.sel != 0 {
		t.Fatalf("hover must not select a file, sel=%d", moved.diff.sel)
	}

	// Find a screen Y that maps to file index 1.
	var clickY int
	found := false
	for y := 1; y < m.height-1; y++ {
		if fi, ok := m.diffTreeFileAt(2, y); ok && fi == 1 {
			clickY = y
			found = true
			break
		}
	}
	if !found {
		t.Fatal("could not find a tree row for file index 1")
	}
	next, _ := step(t, m, tea.MouseClickMsg{X: 2, Y: clickY, Button: tea.MouseLeft})
	if next.diff.sel != 1 {
		t.Fatalf("click sel = %d, want 1", next.diff.sel)
	}
}

func TestRenderDiffAuto_WideIsSplit(t *testing.T) {
	p := New(Config{URL: "http://x"}).styles.P
	patch := "@@ -1 +1 @@\n-a\n+b\n"
	wide := renderDiffAuto(patch, "x.go", p, 140)
	if !strings.Contains(stripANSI(wide), "│") {
		t.Fatal("wide inline diff should be side-by-side")
	}
	narrow := renderDiffAuto(patch, "x.go", p, 80)
	if strings.Contains(stripANSI(narrow), "│") && lipgloss.Width(strings.Split(narrow, "\n")[0]) > 90 {
		t.Fatal("narrow inline diff should stay unified")
	}
}
