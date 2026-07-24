package tui

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/rotemmiz/opcode42/internal/tui/theme"
	opcode42client "github.com/rotemmiz/opcode42/sdk/go"
)

// Diff viewer (plan 08b §1 / 08e §E1). Full-screen reviewer over either:
//   - working tree: GET /vcs/diff?directory=&mode=git  (default — matches
//     opencode diff.open which navigates with mode: "git")
//   - session:      GET /session/{id}/diff             (ctrl+x s toggle)
// Same file-tree + unified patch UI for both sources.

// SnapshotFileDiff is one file's change in a session diff (wire shape
// SnapshotFileDiff: file path, unified patch text, line counts, status).
// The VcsFileDiff wire shape (GET /vcs/diff) is identical, so the working-tree
// source decodes into the same struct (opencode packages/sdk/openapi.json:22402).
type SnapshotFileDiff struct {
	File      string `json:"file"`
	Patch     string `json:"patch"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Status    string `json:"status"` // added | deleted | modified
}

// diffSource selects where the reviewer draws its files from.
type diffSource int

const (
	// sourceSession is GET /session/{id}/diff — the accumulated session patch
	// ("last turn" / session snapshot in opencode). Often empty while the
	// working tree still has live edits — hence not the open default.
	sourceSession diffSource = iota
	// sourceWorkingTree is GET /vcs/diff?directory=<dir>&mode=git — the live
	// working-tree changes (opencode's default diff.open mode: "git").
	sourceWorkingTree
)

// String returns the human label for the summary header ("session"/"working tree").
func (s diffSource) String() string {
	switch s {
	case sourceWorkingTree:
		return "working tree"
	default:
		return "session"
	}
}

// diffState is the full-screen diff reviewer's state (zero value = closed).
type diffState struct {
	open     bool
	loading  bool
	err      error
	source   diffSource         // session or working tree (ctrl+x s)
	leader   bool               // ctrl+x pressed inside the reviewer, awaiting the chord key
	gen      int                // load generation: a stale diffLoadedMsg is discarded
	files    []SnapshotFileDiff // sorted by path on load
	treeRows []diffRow          // flattened tree, cached on load
	sel      int                // selected file index (into files)
	scroll   int                // patch-pane scroll offset (lines)
	folded   map[int]bool       // file index -> patch collapsed
	showTree bool               // file-tree pane visible
	unified  bool               // force unified (v toggles); default false → split when wide
}

// diffLoadedMsg carries a diff (session or working-tree) into the reviewer.
// gen ties the response to the load that issued it so a stale fetch (e.g. from
// a prior source before a ctrl+x s toggle) is discarded rather than populating
// the reviewer with the wrong source's files.
type diffLoadedMsg struct {
	gen   int
	files []SnapshotFileDiff
	err   error
}

// loadDiffCmd fetches the session's accumulated diff (no messageID anchor in v1
// — a message cursor would let "diff this turn"; that's a follow-up). When
// source is sourceWorkingTree it fetches GET /vcs/diff?directory=<dir>&mode=git
// instead (plan 08e §E1); directory comes from the resolved config and may be
// empty (the daemon falls back to its cwd). Both paths return the same
// SnapshotFileDiff shape, so the loaded handler is unchanged. gen stamps the
// returned msg so the handler can discard a stale fetch (from a prior source).
func loadDiffCmd(ctx context.Context, c *opcode42client.Opcode42Client, sessionID, directory string, source diffSource, gen int) tea.Cmd {
	return func() tea.Msg {
		var files []SnapshotFileDiff
		var err error
		switch source {
		case sourceWorkingTree:
			err = c.VCSDiff(ctx, directory, "git", &files)
		default:
			err = c.GetJSON(ctx, "/session/"+sessionID+"/diff", &files)
		}
		return diffLoadedMsg{gen: gen, files: files, err: err}
	}
}

// openDiff opens the reviewer for the current session and kicks off the fetch.
// Default source is the working tree (opencode diff.open → mode: "git"). The
// session snapshot source is reached via ctrl+x s — opening on session was the
// empty-window bug when live edits existed but the snapshot was still [].
func (m Model) openDiff() (Model, tea.Cmd) {
	if m.cfg.SessionID == "" {
		m.status = "open a session to review its diff"
		return m, nil
	}
	m.diff = diffState{open: true, loading: true, source: sourceWorkingTree, showTree: !m.diffTreeHidden, folded: map[int]bool{}}
	m.diff.gen = 1
	return m, loadDiffCmd(m.ctx, m.client, m.cfg.SessionID, m.diffDirectory(), sourceWorkingTree, m.diff.gen)
}

// diffDirectory is the workspace path for GET /vcs/diff. Prefer the session's
// directory (opencode uses session.directory) over the process cwd config.
func (m Model) diffDirectory() string {
	if ss := m.currentSession(); ss != nil && ss.Directory != "" {
		return ss.Directory
	}
	return m.cfg.Directory
}

// reloadDiff re-fetches the reviewer's current source (used after a source
// toggle). The reviewer must already be open. Bumps gen so a fetch in flight
// from the prior source is discarded on arrival. Resets sel/scroll/folded
// because the file set changes entirely between sources (a stale folded[idx]
// would wrongly collapse the new set's same-indexed file).
func (m Model) reloadDiff() (Model, tea.Cmd) {
	m.diff.gen++
	m.diff.loading = true
	m.diff.err = nil
	m.diff.files = nil
	m.diff.treeRows = nil
	m.diff.sel, m.diff.scroll = 0, 0
	m.diff.folded = map[int]bool{}
	return m, loadDiffCmd(m.ctx, m.client, m.cfg.SessionID, m.diffDirectory(), m.diff.source, m.diff.gen)
}

// handleDiffKey routes keys while the diff reviewer is open.
func (m Model) handleDiffKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// ctrl+x leader inside the reviewer: the next key is a chord (ctrl+x s
	// toggles the source — matches opencode's diff_switch_source, plan 08e §E1).
	if m.diff.leader {
		m.diff.leader = false
		if msg.String() == "s" {
			if m.diff.source == sourceSession {
				m.diff.source = sourceWorkingTree
			} else {
				m.diff.source = sourceSession
			}
			m.status = "diff source: " + m.diff.source.String()
			return m.reloadDiff()
		}
		return m, nil
	}
	switch msg.String() {
	case "ctrl+x":
		m.diff.leader = true
		return m, nil
	case "esc", "q":
		m.diff = diffState{} // close + clear
		// Plan 20: diff closed → re-render chrome so the body layers show
		// again (modalClassActive flipped to false). The pre-rendered body
		// is still valid (the diff is read-only); rerenderChrome recomputes
		// the footer/sidebar + animatingCache for the post-diff state.
		m = m.rerenderChrome()
		return m, nil
	case "down", "j", "n", "]":
		return m.diffSelectFile(m.diff.sel + 1), nil
	case "up", "k", "p", "[":
		return m.diffSelectFile(m.diff.sel - 1), nil
	case "g", "home":
		return m.diffSelectFile(0), nil
	case "G", "end":
		return m.diffSelectFile(len(m.diff.files) - 1), nil
	case "ctrl+d", "pgdown", "pgdn":
		m.diff.scroll += m.scrollLines()
		return m, nil
	case "ctrl+u", "pgup":
		m.diff.scroll -= m.scrollLines()
		if m.diff.scroll < 0 {
			m.diff.scroll = 0
		}
		return m, nil
	case " ", "space", "enter": // bubbletea v2: the space bar stringifies as "space"
		if len(m.diff.files) > 0 {
			m.diff.folded[m.diff.sel] = !m.diff.folded[m.diff.sel]
		}
		return m, nil
	case "t":
		m.diff.showTree = !m.diff.showTree
		m.diffTreeHidden = !m.diff.showTree
		m.persist()
		m = m.rerenderChrome()
		return m, nil
	case "v":
		// Toggle unified ↔ split (opencode diff_toggle_view).
		m.diff.unified = !m.diff.unified
		m = m.diffScrollToFirstChange()
		return m, nil
	}
	return m, nil
}

// diffSelectFile selects file index i (clamped) and scrolls the patch pane to
// the first hunk/change — not the file header (opencode focuses the first diff).
func (m Model) diffSelectFile(i int) Model {
	n := len(m.diff.files)
	if n == 0 {
		return m
	}
	if i < 0 {
		i = 0
	}
	if i >= n {
		i = n - 1
	}
	m.diff.sel = i
	return m.diffScrollToFirstChange()
}

// diffScrollToFirstChange sets scroll so the first @@ / +/- lands at the top
// of the patch pane (skipping the filename header).
func (m Model) diffScrollToFirstChange() Model {
	if m.diff.sel < 0 || m.diff.sel >= len(m.diff.files) {
		m.diff.scroll = 0
		return m
	}
	f := m.diff.files[m.diff.sel]
	if m.diff.folded[m.diff.sel] || strings.TrimSpace(f.Patch) == "" {
		m.diff.scroll = 0
		return m
	}
	useSplit := preferSplit(m.diffPatchWidth(), m.diff.unified)
	if useSplit {
		rows := unifiedToSplit(f.Patch)
		// Header (filename) + blank precede the split rows in the pane.
		m.diff.scroll = 2 + firstSplitChangeOffset(rows)
	} else {
		m.diff.scroll = 2 + firstChangeOffset(f.Patch)
	}
	return m
}

// diffPatchWidth is the patch pane's column count for the current layout.
func (m Model) diffPatchWidth() int {
	width := m.width
	if width <= 0 {
		width = m.contentWidth()
	}
	if m.diff.showTree && width >= diffMinSplit {
		return width - diffTreeWidth - 1
	}
	return width
}

// diffMove changes the selected file by d (clamped) and scrolls to first change.
func (m Model) diffMove(d int) Model {
	return m.diffSelectFile(m.diff.sel + d)
}

// diffRow is one rendered tree line: a directory header (fileIdx < 0) or a file.
type diffRow struct {
	indent  int
	text    string
	fileIdx int
}

// diffTreeRows returns the flattened tree, preferring the cache built on load
// (falls back to building it for directly-constructed states, e.g. tests).
func (m Model) diffTreeRows() []diffRow {
	if m.diff.treeRows != nil {
		return m.diff.treeRows
	}
	return buildDiffTreeRows(m.diff.files)
}

// buildDiffTreeRows flattens the (path-sorted) files into directory headers +
// file rows, mirroring opencode's buildFileTree/flattenFileTree shape.
func buildDiffTreeRows(files []SnapshotFileDiff) []diffRow {
	var rows []diffRow
	var prev []string
	for fi, f := range files {
		parts := strings.Split(f.File, "/")
		dirs, base := parts[:len(parts)-1], parts[len(parts)-1]
		common := 0
		for common < len(dirs) && common < len(prev) && dirs[common] == prev[common] {
			common++
		}
		for d := common; d < len(dirs); d++ {
			rows = append(rows, diffRow{indent: d, text: dirs[d] + "/", fileIdx: -1})
		}
		rows = append(rows, diffRow{indent: len(dirs), text: base, fileIdx: fi})
		prev = dirs
	}
	return rows
}

const (
	diffTreeWidth = 34 // file-tree pane width (opencode uses 33)
	diffMinSplit  = 76 // below this, the tree pane is dropped even if enabled
)

// statusSign returns a one-char colored marker for a file's status, pinned to
// the stream surface so it doesn't leave a nil-Bg slab in the tree pane.
func (m Model) statusSign(status string) string {
	ink := m.styles.On(m.styles.P.Bg)
	switch status {
	case "added":
		return ink.Ink(m.styles.P.Green).Render("A")
	case "deleted":
		return ink.Ink(m.styles.P.Red).Render("D")
	default:
		return ink.Ink(m.styles.P.Amber).Render("M")
	}
}

// diffView renders the full-screen reviewer.
func (m Model) diffView() string {
	s := m.styles
	ink := s.On(s.P.Bg)
	switch {
	case m.diff.loading:
		return m.diffCenter(ink.Faint.Render("loading diff…"))
	case m.diff.err != nil:
		return m.diffCenter(ink.Ink(s.P.Red).Render("diff failed: "+m.diff.err.Error()) + "\n\n" + ink.Faint.Render("esc close"))
	case len(m.diff.files) == 0:
		empty := "No changes in this session."
		if m.diff.source == sourceWorkingTree {
			empty = "No working-tree changes."
		}
		return m.diffCenter(ink.Base.Render(empty) + "\n\n" + ink.Faint.Render("esc close"))
	}

	width, height := m.width, m.height
	if width <= 0 {
		width = m.contentWidth()
	}
	if height <= 0 {
		height = 24
	}

	// Summary header + key hints, then the panes fill the rest.
	var adds, dels int
	for _, f := range m.diff.files {
		adds, dels = adds+f.Additions, dels+f.Deletions
	}
	summary := ink.Section.Render("Diff") + ink.Faint.Render(fmt.Sprintf(" · %s · %d files · ", m.diff.source, len(m.diff.files))) +
		ink.Ink(s.P.Green).Render(fmt.Sprintf("+%d", adds)) + ink.Space() +
		ink.Ink(s.P.Red).Render(fmt.Sprintf("-%d", dels))
	hints := ink.Faint.Render("j/k file · mouse select · space fold · ctrl+d/u scroll · t tree · v view · ctrl+x s source · esc close")
	bodyH := height - 2 // summary + hints
	if bodyH < 1 {
		bodyH = 1
	}

	showTree := m.diff.showTree && width >= diffMinSplit
	patchW := width
	var panes string
	if showTree {
		patchW = width - diffTreeWidth - 1
		tree := m.diffTreePane(diffTreeWidth, bodyH)
		sep := strings.TrimRight(strings.Repeat(lipgloss.NewStyle().Foreground(s.P.BorderSoft).Render("│")+"\n", bodyH), "\n")
		patch := m.diffPatchPane(patchW, bodyH)
		panes = lipgloss.JoinHorizontal(lipgloss.Top, tree, sep, patch)
	} else {
		panes = m.diffPatchPane(patchW, bodyH)
	}

	return summary + "\n" + panes + "\n" + hints
}

// diffCenter centers a short message on the full screen.
func (m Model) diffCenter(body string) string {
	return centerScreen(m.width, m.height, body)
}

// diffTreePane renders the file-tree pane windowed around the selection.
// Every cell pins stream Bg via Styles.On — status signs and +/- stats used
// to be Foreground-only (nil Bg), which left black slabs on the tree.
func (m Model) diffTreePane(width, height int) string {
	s := m.styles
	ink := s.On(s.P.Bg)
	rows := m.diffTreeRows()
	selRow := 0
	for i, r := range rows {
		if r.fileIdx == m.diff.sel {
			selRow = i
			break
		}
	}
	start, end := windowAround(selRow, len(rows), height)

	var lines []string
	for i := start; i < end; i++ {
		r := rows[i]
		pad := strings.Repeat("  ", r.indent)
		if r.fileIdx < 0 { // directory header
			lines = append(lines, ink.Row(width, ink.Faint.Render(truncate(pad+r.text, width))))
			continue
		}
		f := m.diff.files[r.fileIdx]
		sign := statusSignPlain(f.Status)
		plain := pad + sign + " " + r.text
		if r.fileIdx == m.diff.sel {
			lines = append(lines, s.Selection.Width(width).Render(truncate(plain, width)))
			continue
		}
		stats := ink.Ink(s.P.Green).Render(fmt.Sprintf("+%d", f.Additions)) + ink.Space() +
			ink.Ink(s.P.Red).Render(fmt.Sprintf("-%d", f.Deletions))
		namePlain := truncate(plain, width-lipgloss.Width(stats)-1)
		nameStyled := m.styleDiffTreeName(ink, pad, f.Status, namePlain)
		gap := width - lipgloss.Width(nameStyled) - lipgloss.Width(stats)
		if gap < 1 {
			gap = 1
		}
		gapStr := lipgloss.NewStyle().Background(ink.Bg).Render(strings.Repeat(" ", gap))
		lines = append(lines, ink.Row(width, nameStyled+gapStr+stats))
	}
	for len(lines) < height {
		lines = append(lines, ink.Row(width, ""))
	}
	return lipgloss.NewStyle().Width(width).Background(s.P.Bg).Render(strings.Join(lines, "\n"))
}

// statusSignPlain is the unstyled one-char status marker (width/truncate math).
func statusSignPlain(status string) string {
	switch status {
	case "added":
		return "A"
	case "deleted":
		return "D"
	default:
		return "M"
	}
}

// styleDiffTreeName paints a truncated plain "pad SIGN path" label with
// surface-ink colors so truncate runs on plain text first.
func (m Model) styleDiffTreeName(ink theme.SurfaceInk, pad, status, namePlain string) string {
	sign := statusSignPlain(status)
	prefix := pad + sign + " "
	path := namePlain
	if strings.HasPrefix(namePlain, prefix) {
		path = strings.TrimPrefix(namePlain, prefix)
	} else if i := strings.Index(namePlain, sign); i >= 0 {
		rest := namePlain[i+len(sign):]
		path = strings.TrimPrefix(rest, " ")
		pad = namePlain[:i]
	}
	return pad + m.statusSign(status) + ink.Space() + ink.Base.Render(path)
}

// diffTreeFileAt maps a mouse (x,y) to a file index in the tree pane, or
// ok=false when the point misses a selectable file row.
func (m Model) diffTreeFileAt(x, y int) (int, bool) {
	if !m.diff.open || len(m.diff.files) == 0 {
		return 0, false
	}
	width, height := m.width, m.height
	if width <= 0 || height <= 0 {
		return 0, false
	}
	showTree := m.diff.showTree && width >= diffMinSplit
	if !showTree || x < 0 || x >= diffTreeWidth {
		return 0, false
	}
	bodyH := height - 2
	if bodyH < 1 {
		return 0, false
	}
	// y=0 is the summary; tree rows start at y=1.
	if y < 1 || y >= 1+bodyH {
		return 0, false
	}
	rows := m.diffTreeRows()
	selRow := 0
	for i, r := range rows {
		if r.fileIdx == m.diff.sel {
			selRow = i
			break
		}
	}
	start, end := windowAround(selRow, len(rows), bodyH)
	i := start + (y - 1)
	if i < start || i >= end || i >= len(rows) {
		return 0, false
	}
	if rows[i].fileIdx < 0 {
		return 0, false
	}
	return rows[i].fileIdx, true
}

// hunkRe matches the @@ -oldStart[,oldLen] +newStart[,newLen] @@ header.
// Capture groups: (1) oldStart, (2) newStart.
var hunkRe = regexp.MustCompile(`^@@\s+-(\d+)(?:,\d+)?\s+\+(\d+)(?:,\d+)?\s+@@`)

// gutterWidth is the number of visible columns reserved for the line-number
// gutter (two numbers + a separator, e.g. "123 456 │ ").  The format is
// right-aligned in a fixed field of gutterNumWidth digits each.
const (
	gutterNumWidth = 4   // digits per side (handles up to 9999-line files)
	gutterSep      = "│" // vertical bar between gutter and code body
	// gutterTotalWidth is gutterNumWidth*2 + 1 (space) + 1 (sep) + 1 (space) = 11
	gutterTotalWidth = gutterNumWidth*2 + 3
	// signWidth is the column between the gutter and the code body that carries
	// the +/-/space marker (colored with Diff.HighlightAdded/Removed, mirroring
	// opencode's addedSignColor/removedSignColor). It is 1 visible char.
	signWidth = 1
)

// diffLineKind categorises a unified-diff source line.
type diffLineKind int

const (
	diffLineContext diffLineKind = iota // space-prefixed or bare context
	diffLineAdded                       // +
	diffLineRemoved                     // -
	diffLineHunk                        // @@
	diffLineMeta                        // ---/+++/diff /index
)

// classifyDiffLine returns the kind of a unified-diff line.
func classifyDiffLine(line string) diffLineKind {
	switch {
	case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"),
		strings.HasPrefix(line, "diff "), strings.HasPrefix(line, "index "):
		return diffLineMeta
	case strings.HasPrefix(line, "@@"):
		return diffLineHunk
	case strings.HasPrefix(line, "+"):
		return diffLineAdded
	case strings.HasPrefix(line, "-"):
		return diffLineRemoved
	default:
		return diffLineContext
	}
}

// diffPatchPane renders the selected file's unified patch (folded → just a hint),
// full-row background-tinted with a line-number gutter, syntax-highlighted code
// bodies, and windowed to height by the scroll offset.
//
// M6 changes vs the old implementation:
//  1. Full-row background tint: each diff line row is painted end-to-end with
//     Diff.AddedBg / Diff.RemovedBg / Diff.ContextBg. The old implementation
//     only colored the text spans.
//  2. Line-number gutter: parsed from @@ hunk headers; old/new numbers tracked
//     per line and rendered in a left gutter with its own bg.
//  3. Hunk headers: rendered in Diff.HunkHeader color on Diff.ContextBg.
//  4. Syntax-highlighted code bodies: each code line (sign stripped) is passed
//     through highlightCodeBg() with the row background, so syntax fg is
//     composed with the diff bg without transparent gaps.
//  5. Colored +/- sign marker: renderDiffCodeLine prefixes each code body with a
//     one-column +/-/space marker colored with Diff.HighlightAdded/Removed
//     (opencode's addedSignColor/removedSignColor) — a colorblind-safe cue the
//     background tint alone doesn't give.
//
// Anti-bleed: highlightCodeBg sets Background(rowBg) on every token style.
// After the syntax-highlighted body we post-pad each row to exactly width with
// the row background so trailing cells are painted and lipgloss.Width(row)==width.
func (m Model) diffPatchPane(width, height int) string {
	s := m.styles
	if m.diff.sel >= len(m.diff.files) {
		return padLines(nil, height)
	}
	f := m.diff.files[m.diff.sel]

	if m.diff.folded[m.diff.sel] {
		body := []string{
			s.Base.Bold(true).Render(truncate(f.File, width)),
			"",
			s.Faint.Render("(folded — space to expand)"),
		}
		return padLines(padDiffLines(body, width, m.styles.P.Bg), height)
	}

	noPatch := strings.TrimSpace(f.Patch) == ""
	if !noPatch && preferSplit(width, m.diff.unified) {
		return m.diffPatchPaneSplit(f, width, height)
	}

	// Unified path: header + blank + patch lines, windowed by scroll.
	raw := []string{f.File, ""}
	if noPatch {
		raw = append(raw, "(no textual patch — "+f.Status+")")
	} else {
		raw = append(raw, strings.Split(f.Patch, "\n")...)
	}
	start, end := windowFromAnchor(m.diff.scroll, len(raw), height)

	oldLine, newLine := 0, 0
	for i := 2; i < start && i < len(raw); i++ {
		l := raw[i]
		if strings.HasPrefix(l, "@@") {
			if sub := hunkRe.FindStringSubmatch(l); sub != nil {
				o, _ := strconv.Atoi(sub[1])
				n, _ := strconv.Atoi(sub[2])
				oldLine = o - 1
				newLine = n - 1
			}
		} else {
			oldLine, newLine = advanceDiffLineNumbers(l, oldLine, newLine)
		}
	}

	codeWidth := width - gutterTotalWidth
	if codeWidth < 1 {
		codeWidth = 1
	}

	out := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		line := raw[i]
		switch {
		case i == 0:
			row := s.Base.Bold(true).Render(truncate(line, width))
			out = append(out, padRow(row, width, s.P.Bg))

		case i == 1:
			out = append(out, padRow("", width, s.P.Bg))

		case noPatch:
			out = append(out, padRow(s.Faint.Render(line), width, s.P.Bg))

		case strings.HasPrefix(line, "@@"):
			if sub := hunkRe.FindStringSubmatch(line); sub != nil {
				oldLine, _ = strconv.Atoi(sub[1])
				newLine, _ = strconv.Atoi(sub[2])
				oldLine--
				newLine--
			}
			gutterStr := m.renderGutter(-1, -1, diffLineHunk)
			bodyStr := lipgloss.NewStyle().
				Foreground(s.P.Diff.HunkHeader).
				Background(s.P.Diff.ContextBg).
				Render(truncate(line, codeWidth))
			out = append(out, padRow(gutterStr+bodyStr, width, s.P.Diff.ContextBg))

		default:
			kind := classifyDiffLine(line)
			oldLine, newLine = advanceDiffLineNumbers(line, oldLine, newLine)
			gutterStr := m.renderGutter(oldLine, newLine, kind)
			bodyStr := m.renderDiffCodeLine(line, kind, codeWidth, f.File)
			var rowBg theme.Color
			switch kind {
			case diffLineAdded:
				rowBg = s.P.Diff.AddedBg
			case diffLineRemoved:
				rowBg = s.P.Diff.RemovedBg
			default:
				rowBg = s.P.Diff.ContextBg
			}
			out = append(out, padRow(gutterStr+bodyStr, width, rowBg))
		}
	}
	return padLinesWidth(out, height, width, s.P.Bg)
}

// diffPatchPaneSplit renders the selected file as side-by-side columns.
func (m Model) diffPatchPaneSplit(f SnapshotFileDiff, width, height int) string {
	s := m.styles
	rows := unifiedToSplit(f.Patch)
	// Prefix filename + blank so scroll offsets match the unified path
	// (first-change scroll lands on the first hunk at index 2+).
	type line struct {
		kind string // "hdr" | "blank" | "row"
		row  splitRow
	}
	raw := make([]line, 0, len(rows)+2)
	raw = append(raw, line{kind: "hdr"}, line{kind: "blank"})
	for _, r := range rows {
		raw = append(raw, line{kind: "row", row: r})
	}
	start, end := windowFromAnchor(m.diff.scroll, len(raw), height)
	out := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		switch raw[i].kind {
		case "hdr":
			out = append(out, padRow(s.Base.Bold(true).Render(truncate(f.File, width)), width, s.P.Bg))
		case "blank":
			out = append(out, padRow("", width, s.P.Bg))
		default:
			out = append(out, strings.Split(renderSplitRows([]splitRow{raw[i].row}, f.File, s.P, width), "\n")[0])
		}
	}
	return padLinesWidth(out, height, width, s.P.Bg)
}

// advanceDiffLineNumbers updates the old/new line number counters based on the
// type of unified-diff line. Called in patch-line order.
//
// Convention:
//   - '+' lines (not "+++") advance newLine only.
//   - '-' lines (not "---") advance oldLine only.
//   - context lines (space or bare) advance both.
//   - meta (---/+++/diff/index) and hunk (@@) lines: no advance (caller handles @@).
//
// IMPORTANT: meta patterns (---/+++) must be checked BEFORE the single-char
// +/- patterns because "---" has prefix "-" and "+++" has prefix "+".
func advanceDiffLineNumbers(line string, oldLine, newLine int) (int, int) {
	switch {
	// Meta lines — must be checked before single-char +/- to avoid misclassifying
	// "---" as a removed line and "+++" as an added line.
	case strings.HasPrefix(line, "@@"),
		strings.HasPrefix(line, "---"),
		strings.HasPrefix(line, "+++"),
		strings.HasPrefix(line, "diff "),
		strings.HasPrefix(line, "index "):
		return oldLine, newLine
	case strings.HasPrefix(line, "+"):
		return oldLine, newLine + 1
	case strings.HasPrefix(line, "-"):
		return oldLine + 1, newLine
	default: // context (space-prefixed or bare)
		return oldLine + 1, newLine + 1
	}
}

// renderGutter renders the fixed-width left gutter showing old/new line numbers.
// For added lines: blank old number, newLine shown. For removed: oldLine shown,
// blank new number. For context: both numbers. For hunk/meta: both blank.
//
// Gutter format (gutterTotalWidth = 11 visible chars):
//
//	"OOOO NNNN │ "
//	 old  new  sep
//
// where OOOO/NNNN are right-aligned in gutterNumWidth=4. A value of -1 means
// "do not show" → rendered as spaces.
//
// Plan 17 Workstream C: delegates to the palette-pure renderGutterP so the
// inline-diff path (toolrender.go) and the full-screen reviewer share one
// implementation. The shared helper lives in diffrender.go.
func (m Model) renderGutter(oldLine, newLine int, kind diffLineKind) string {
	return renderGutterP(m.styles.P, oldLine, newLine, kind)
}

// renderDiffCodeLine renders the code body of a single diff line: a colored
// +/-/space sign marker followed by the syntax-highlighted code, all on the
// row's diff background, truncated to codeWidth (sign column included).
//
// The leading +/- sign is colored with Diff.HighlightAdded / HighlightRemoved
// (opencode's addedSignColor / removedSignColor — `<diff>` props in
// routes/session/index.tsx:2212). It is the colorblind-friendly cue that the
// background tint alone does not provide.
//
// For meta lines (---/+++/diff/index), the whole line is rendered in the faint
// color (no syntax — these are not source code).
//
// Plan 17 Workstream C: delegates to the palette-pure renderDiffCodeLineP so
// the inline-diff path (toolrender.go) and the full-screen reviewer share one
// implementation. The shared helper lives in diffrender.go.
func (m Model) renderDiffCodeLine(line string, kind diffLineKind, codeWidth int, filename string) string {
	return renderDiffCodeLineP(m.styles.P, line, kind, codeWidth, filename)
}

// padRow pads a rendered row string (which may contain ANSI escapes) to exactly
// width visible columns by appending spaces with Background(bg). This ensures
// the rightmost cells are painted with the row background and no transparent
// trailing gap exists.
//
// Mechanism: lipgloss.Width() strips ANSI and returns visible column count.
// We subtract the visible width of row from width to get the pad length, then
// render that many spaces with Background(bg). If row is already >= width we
// truncate using lipgloss's own ansi-aware truncation via Render(Width(width)).
func padRow(row string, width int, bg theme.Color) string {
	visible := lipgloss.Width(row)
	if visible >= width {
		// Truncate to exactly width using a lipgloss Width constraint so ANSI
		// accounting is correct. We pass through a plain style (no extra colors)
		// because the row already has all its colors embedded.
		return lipgloss.NewStyle().MaxWidth(width).Render(row)
	}
	pad := width - visible
	trailing := lipgloss.NewStyle().Background(bg).Render(strings.Repeat(" ", pad))
	return row + trailing
}

// padDiffLines pads each element of lines to width using padRow, so that
// non-diff rows (file header, spacer, folded hint) are also background-filled.
func padDiffLines(lines []string, width int, bg theme.Color) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = padRow(l, width, bg)
	}
	return out
}

// TODO(08c M6 split-mode): when split-mode is implemented, add a
// diffLineStyleSimple helper that maps +/-/@@/meta → a lipgloss.Style for the
// split-pane's simpler rendering path (no gutter, no bg-tint compositing).
// For now the unified-mode path (diffPatchPane) handles everything via
// renderDiffCodeLine + renderGutter.

// padLines pads (or trims) a block to exactly height lines.
func padLines(lines []string, height int) string {
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// padLinesWidth is like padLines but additionally ensures that every line is
// exactly width visible characters wide by padding short lines with bg-colored
// spaces. This is used by diffPatchPane to guarantee full-width fill on every
// row including the empty padding lines at the bottom of a short patch.
func padLinesWidth(lines []string, height, width int, bg theme.Color) string {
	if len(lines) > height {
		lines = lines[:height]
	}
	out := make([]string, len(lines), height)
	for i, l := range lines {
		out[i] = padRow(l, width, bg)
	}
	emptyRow := padRow("", width, bg)
	for len(out) < height {
		out = append(out, emptyRow)
	}
	return strings.Join(out, "\n")
}

// sortFileDiffs orders diffs by path so the tree + selection indexes are stable.
func sortFileDiffs(files []SnapshotFileDiff) {
	sort.Slice(files, func(i, j int) bool { return files[i].File < files[j].File })
}
