package tui

import (
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"

	"github.com/rotemmiz/opcode42/internal/tui/theme"
)

// U7 — chrome: the bottom status bar and the right sidebar (design components.jsx
// StatusBar/Sidebar). Both read from the mirrored store; nothing is fabricated —
// fields the daemon hasn't reported simply render as zero.

// sidebarWidth is the right sidebar's column count, matching opencode's full
// TUI (tui/routes/session/sidebar.tsx:31 `width={42}`). Plan 17 §A2 corrected
// the prior 28-col constant to the source-grounded 42.
const sidebarWidth = 42

// sidebarContentWidth is the text wrap width inside the sidebar panel after
// the left border column and Padding(1, 2) (plan 08h H2).
const sidebarContentWidth = sidebarWidth - 1 - 4 // border + padL + padR

// currentSession returns the open session (or nil).
func (m Model) currentSession() *Session {
	for i := range m.store.sessions {
		if m.store.sessions[i].ID == m.cfg.SessionID {
			return &m.store.sessions[i]
		}
	}
	return nil
}

// modeName is the status bar's "mode" label. opencode has two renderings:
//   - the run mini-TUI shows "BUILD"/"SHELL"/"EXIT" (uppercase) —
//     footer.view.tsx:384-390.
//   - the full TUI shows the agent name Title-cased (or "Shell" in shell mode)
//     — tui/component/prompt/index.tsx:1442-1444 (Locale.titlecase(agent().name)).
//
// Opcode42 follows the full-TUI convention: the active agent Title-cased when
// set (falling back to "Build"), "Shell" when the composer is in `!` shell mode,
// and "Exit" while the two-press ctrl+c guard is armed. The chip's foreground
// color (modeColor below) carries the mode semantic; the chip background is a
// neutral lift (BgSel).
func (m Model) modeName() string {
	if m.exiting {
		return "Exit"
	}
	if m.shellMode {
		return "Shell"
	}
	if m.agent != "" {
		return titleCase(m.agent)
	}
	return "Build"
}

// modeColor is the status-bar chip foreground for the current mode, mirroring
// opencode's modeColor memo (footer.view.tsx:391-401): error/red for exit,
// warning/amber for shell, highlight/blue for build.
func (m Model) modeColor(p theme.Palette) theme.Color {
	if m.exiting {
		return p.Red
	}
	if m.shellMode {
		return p.Amber
	}
	return p.Blue
}

// titleCase returns s with its first rune upper-cased and the rest left alone
// (matching opencode's Locale.titlecase for single-word agent names like
// "build" → "Build", "researcher" → "Researcher"). Agent names are simple
// lowercase identifiers from GET /agent, so no locale-aware special-casing
// is needed.
func titleCase(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// sidebarVisible reports whether the right sidebar is shown: only on the session
// screen, when enabled, and when the terminal is wide/tall enough. Plan 17 §A2:
// the width threshold is >= 121, matching opencode's `width > 120`
// (tui/routes/session/index.tsx:263) — the sidebar is a "wide" affordance, not
// a "narrow" one, so it appears only when there's room for a 42-col sidebar
// plus a usable stream column.
func (m Model) sidebarVisible() bool {
	if m.immersive.cinema {
		return false
	}
	return m.screen == ScreenSession && !m.sidebarHidden && m.width >= 121 && m.height >= 10
}

// leftColumnWidth is the width available to the stream + composer + status bar —
// the full width less the sidebar when it's shown. Computed without rendering so
// the Update path (resizeComposer) and the render path agree; a unit test pins
// lipgloss.Width(sidebarView()) == sidebarWidth so the constant stays honest.
func (m Model) leftColumnWidth() int {
	if m.sidebarVisible() {
		return m.width - sidebarWidth
	}
	if m.width == 0 {
		return 0
	}
	return m.width
}

// gitBranchCache memoizes gitBranch results per directory with a TTL (plan 19
// §4). Without this, sidebarView calls gitBranch on every frame — including
// pure scroll — spawning an exec.Command subprocess 20-200×/s. The cache is a
// sync.Map so it survives across Model value-copies (the Model is a value type
// in Bubble Tea's Update loop). Entries expire after gitBranchTTL so a branch
// switch is picked up without a TUI restart.
var gitBranchCache sync.Map // map[string]gitBranchEntry

type gitBranchEntry struct {
	branch  string
	fetched time.Time
}

const gitBranchTTL = 5 * time.Second

// gitBranch returns the current git branch name for the given directory, or ""
// when the directory is not a git repo or git is unavailable. Best-effort — any
// error (no git, no repo, detached HEAD) produces an empty string so callers
// can skip the branch display rather than show a confusing error.
//
// Results are cached per directory for gitBranchTTL (plan 19 §4) so the
// sidebar's per-frame call doesn't spawn a subprocess on every render.
func gitBranch(dir string) string {
	if dir == "" {
		return ""
	}
	if v, ok := gitBranchCache.Load(dir); ok {
		e := v.(gitBranchEntry)
		if time.Since(e.fetched) < gitBranchTTL {
			return e.branch
		}
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		gitBranchCache.Store(dir, gitBranchEntry{branch: "", fetched: time.Now()})
		return ""
	}
	branch := strings.TrimSpace(string(out))
	if branch == "HEAD" {
		// Detached HEAD — not meaningful to display.
		branch = ""
	}
	gitBranchCache.Store(dir, gitBranchEntry{branch: branch, fetched: time.Now()})
	return branch
}

// statusBarView renders the prompt hint row (plan 08g). Historically this was
// a separate BgPanel strip under the textarea carrying mode + model + hints.
// Mode/model now live inside composerView's elevated box; this helper remains
// for tests and any caller that only needs the under-box hint/status line.
func (m Model) statusBarView(width int) string {
	return m.composerHintLine(width)
}

// statusBarBackground is retained for plan 17 §F3 tests. After 08g the session
// route no longer paints a separate BgPanel strip — the hint row sits on the
// canvas base Bg — but the token remains the panel lift for callers that still
// assert chrome surface contrast against the composer.
func (m Model) statusBarBackground() theme.Color { return m.styles.P.BgPanel }

// mcpDotColor maps an MCP server status to its sidebar dot color, mirroring
// opencode's dot() helper (feature-plugins/sidebar/mcp.tsx:20-27).
func mcpDotColor(status string, p theme.Palette) theme.Color {
	switch status {
	case "connected":
		return p.Green
	case "failed", "needs_client_registration":
		return p.Red
	case "needs_auth":
		return p.Amber
	default:
		return p.FgFaint
	}
}

// mcpStatusLabel renders a short human label for an MCP status, mirroring
// opencode's status Switch (feature-plugins/sidebar/mcp.tsx:61-69).
func mcpStatusLabel(status string) string {
	switch status {
	case "connected":
		return "Connected"
	case "disabled":
		return "Disabled"
	case "needs_auth":
		return "Needs auth"
	case "needs_client_registration":
		return "Needs client ID"
	case "failed":
		return "Failed"
	default:
		return status
	}
}

// sidebarView renders the right sidebar at full height matching opencode's scene
// 06-markdown-reasoning layout:
//
//   - Session title (bold)
//   - CONTEXT section: token counts (input/output) + cost
//   - LSP section: server count with a green/muted status dot
//   - Footer: cwd path + Opcode42 version tag
//
// Each section header uses s.Dim (all-caps muted label) and each row is a plain
// Base+Faint pair — mirrors opencode sidebar.tsx label/value pattern.
//
// Surface fill: the whole panel is rendered through Surface(BgPanel) so every
// padding cell inside the bordered block carries the panel background color
// rather than the terminal default. (plan 08c M8 / Tier 0 fill rule)
func (m Model) sidebarView() string {
	s := m.styles
	// Pin text + dots to BgPanel. Shared Base/Dim/… use stream Bg; on the
	// light theme that left stream-colored (or, pre-pin, black) slabs inside
	// the panel for every glyph whose style did not own the surface.
	panelBg := s.P.BgPanel
	base := s.Base.Background(panelBg)
	dim := s.Dim.Background(panelBg)
	faint := s.Faint.Background(panelBg)
	section := s.Section.Background(panelBg)
	var b strings.Builder

	title := "session"
	dir := m.cfg.Directory
	if ss := m.currentSession(); ss != nil {
		if ss.Title != "" {
			title = ss.Title
		}
		if ss.Directory != "" {
			dir = ss.Directory
		}
	}

	// Session title: wrap to content width (opencode wraps; plan 08h H2 — no
	// needless ellipsis when the panel has room for more lines).
	b.WriteString(section.Width(sidebarContentWidth).Render(title) + "\n\n")

	// CONTEXT section — last-assistant token total + % of context window +
	// session cost (opencode feature-plugins/sidebar/context.tsx). Not the
	// session.Tokens in/out aggregates (those can sum many turns into
	// nonsensical multi-million "in" counts).
	b.WriteString(dim.Render("CONTEXT") + "\n")
	ctx := m.sidebarContext()
	b.WriteString(base.Render(humanInt(ctx.tokens)) + faint.Render(" tokens") + "\n")
	b.WriteString(base.Render(strconv.Itoa(ctx.percent)) + faint.Render("% used") + "\n")
	b.WriteString(faint.Render(fmt.Sprintf("$%.2f spent", ctx.cost)) + "\n")

	b.WriteString("\n")

	// MCP section (opencode sidebar/mcp.tsx, order 200) — server status list,
	// one row per configured server with a status dot, shown only when at
	// least one server is configured (mirrors the plugin's
	// `<Show when={list().length > 0}>`).
	if len(m.mcpServers) > 0 {
		b.WriteString(dim.Render("MCP") + "\n")
		for _, srv := range m.mcpServers {
			dot := s.InkOn(mcpDotColor(srv.Status, s.P), panelBg).Render("•")
			label := srv.Name
			if lbl := mcpStatusLabel(srv.Status); lbl != "" {
				label += "  " + lbl
			}
			b.WriteString(dot + s.SpaceOn(panelBg) + base.Render(truncate(label, sidebarWidth-4)) + "\n")
		}
		b.WriteString("\n")
	}

	// LSP section (opencode sidebar/lsp.tsx, order 300) — one row per running
	// LSP client with a connected/error status dot; "servers will activate as
	// files are read" placeholder when none have spawned yet (lsp is lazy —
	// see internal/server/lsp_handlers.go).
	b.WriteString(dim.Render("LSP") + "\n")
	if len(m.lspServers) == 0 {
		b.WriteString(faint.Render("LSPs will activate as files are read") + "\n")
	} else {
		for _, it := range m.lspServers {
			col := s.P.Green
			if it.Status != "connected" {
				col = s.P.Red
			}
			dot := s.InkOn(col, panelBg).Render("•")
			label := it.ID
			if it.Root != "" {
				label += " " + it.Root
			}
			b.WriteString(dot + s.SpaceOn(panelBg) + faint.Render(truncate(label, sidebarWidth-4)) + "\n")
		}
	}

	// AGENTS section (plan 08e §C3 / 08h H5) — live sub-agent status, only while
	// the open session has children. Renamed from TASKS so it is not confused
	// with session todos (tasks dock). Status dot (spinner while running, ✓
	// when completed) + the child's subagentLabel. Omitted when no children.
	if kids := m.childrenOf(m.cfg.SessionID); len(kids) > 0 {
		b.WriteString("\n")
		b.WriteString(dim.Render("AGENTS") + "\n")
		for _, kid := range kids {
			status := m.childStatus(kid.ID)
			var glyph string
			var col theme.Color
			switch status {
			case "running":
				frame := spinnerFrames[m.animFrame%len(spinnerFrames)]
				glyph, col = frame, s.P.Accent()
			case "error":
				glyph, col = "✗", s.P.Red
			case "cancelled":
				glyph, col = "○", s.P.FgFaint
			case "completed":
				glyph, col = "✓", s.P.Green
			default:
				glyph, col = "•", s.P.FgFaint
			}
			dot := s.InkOn(col, panelBg).Render(glyph)
			label := truncate(subagentLabel(kid), sidebarContentWidth-2)
			b.WriteString(dot + s.SpaceOn(panelBg) + base.Render(label) + "\n")
		}
	}

	body := b.String()

	// Footer pinned to the bottom: cwd + branch (wrapped, no ellipsis), then
	// green • Opcode42 version (opencode sidebar footer.tsx:67-77; plan 08h H3).
	// Trailing blank lifts the block off the terminal floor inside the padded panel.
	var foot strings.Builder
	if dir != "" {
		cwd := collapseHome(dir)
		// Wrap path and branch separately so long repos stay readable — never
		// truncate with "…" (sidebar has vertical room; stream wrap rule).
		foot.WriteString(faint.Width(sidebarContentWidth).Render(cwd) + "\n")
		if br := gitBranch(dir); br != "" {
			foot.WriteString(dim.Width(sidebarContentWidth).Render(br) + "\n")
		}
	}
	dot := s.InkOn(s.P.Green, panelBg).Render("•")
	// Space + label must own panelBg; an unstyled " " becomes stream-Bg white
	// on the light sidebar (same for Bold — rebuild from InkOn so Bg sticks).
	foot.WriteString(dot + s.SpaceOn(panelBg) +
		s.InkOn(s.P.Fg, panelBg).Bold(true).Render("Opcode42") +
		faint.Render(" dev") + "\n")

	pad := m.height - lipgloss.Height(body) - lipgloss.Height(foot.String())
	if pad < 0 {
		pad = 0
	}
	panel := body + strings.Repeat("\n", pad) + foot.String()

	// Pin the sidebar surface background so every padding/fill cell inside the
	// panel is owned by BgPanel rather than left transparent — Surface() is the
	// shared helper for this pattern (plan 08c M0).
	return s.Surface(s.P.BgPanel).
		Border(lipgloss.NormalBorder(), false, false, false, true).
		BorderForeground(s.P.Border).
		BorderBackground(s.P.BgPanel).
		Width(sidebarWidth). // lipgloss v2: Width includes the border column (was -1 in v1)
		Height(m.height).
		Padding(1, 2). // opencode sidebar.tsx:31-36 (plan 08g / 08f §L.1)
		Render(panel)
}

// defaultContextLimit is the fallback context-window size used when computing
// "% used" / the usage chip when the providers cache is empty or the
// last/active model isn't found. Opencode leaves percent null (renders as 0%)
// when the model isn't resolved; we keep a denominator so the chip still
// shows a percent once tokens exist.
const defaultContextLimit = 128000

// sidebarContextStats is the CONTEXT panel's three numbers (opencode
// sidebar/context.tsx): token total from the last assistant message with
// output > 0, percent of that model's context window, and session spend.
type sidebarContextStats struct {
	tokens  int
	percent int
	cost    float64
}

// sidebarContext computes the CONTEXT panel stats. tokens = input+output+
// reasoning+cache on the last assistant turn with output > 0 (not the
// session-lifetime aggregate — that produced multi-million "in" figures).
func (m Model) sidebarContext() sidebarContextStats {
	var cost float64
	if ss := m.currentSession(); ss != nil {
		cost = ss.Cost
	}
	msgs := m.store.messages[m.cfg.SessionID]
	var last *Message
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && msgs[i].Tokens.Output > 0 {
			last = &msgs[i]
			break
		}
	}
	if last == nil {
		return sidebarContextStats{cost: cost}
	}
	tokens := int(last.Tokens.Total())
	limit := m.contextLimitFor(last.ProviderID, last.ModelID)
	if limit <= 0 {
		limit = m.contextLimitForActiveModel()
	}
	if limit <= 0 {
		limit = defaultContextLimit
	}
	pct := 0
	if limit > 0 && tokens > 0 {
		pct = int(math.Round(float64(tokens) / float64(limit) * 100))
	}
	return sidebarContextStats{tokens: tokens, percent: pct, cost: cost}
}

// contextLimitFor resolves a specific provider/model's context-window size
// from the cached catalog (opencode looks up last.providerID/modelID).
func (m Model) contextLimitFor(provider, model string) int {
	if provider == "" || model == "" {
		return 0
	}
	for _, ch := range m.choices {
		if ch.Provider == provider && ch.Model == model {
			return ch.ContextLimit
		}
	}
	return 0
}

// contextLimitForActiveModel resolves the active model's context-window size
// from the cached providers catalog (m.choices). Returns 0 when the cache is
// empty or the active model isn't in it — callers fall back to
// defaultContextLimit in that case. Synchronous so the gauge renders on
// session switch without waiting for a re-fetch (plan 08e §E5).
func (m Model) contextLimitForActiveModel() int {
	if !m.model.ok() {
		return 0
	}
	return m.contextLimitFor(m.model.Provider, m.model.Model)
}

// usageChip formats the opencode prompt usage line (prompt/index.tsx:259-277):
// "<tokens> (<pct%>) · $<cost>" from the last assistant message with
// tokens.output > 0 plus the session cost. Empty when nothing to show.
func (m Model) usageChip() string {
	ctx := m.sidebarContext()
	if ctx.tokens <= 0 {
		return ""
	}
	context := fmt.Sprintf("%s (%d%%)", formatNumber(ctx.tokens), ctx.percent)
	parts := []string{context}
	if ctx.cost > 0 {
		parts = append(parts, fmt.Sprintf("$%.4f", ctx.cost))
	}
	return strings.Join(parts, " · ")
}

// humanInt formats n with thousands separators (1234 → "1,234").
func humanInt(n int) string {
	s := strconv.Itoa(n)
	if n < 1000 {
		return s
	}
	var out []byte
	for i, d := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, d)
	}
	return string(out)
}

func truncate(s string, n int) string {
	if n <= 0 { // no room — drop it rather than overflow the column
		return ""
	}
	if lipgloss.Width(s) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	r := []rune(s)
	if len(r) > n-1 {
		r = r[:n-1]
	}
	return string(r) + "…"
}

// padRight left-aligns s in a field of width by right-padding with spaces.
func padRight(s string, width int) string {
	w := lipgloss.Width(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

// wrapPlain word-wraps (and hard-breaks) plain text to at most n columns.
// Unlike truncate, nothing is dropped — chat-stream copy uses this so long
// paths/commands/prose reflow instead of ending in "…".
func wrapPlain(s string, n int) string {
	if n <= 0 {
		return s
	}
	if lipgloss.Width(s) <= n && !strings.Contains(s, "\n") {
		return s
	}
	return lipgloss.Wrap(s, n, "")
}

// prefixWrap renders prefix + body with body wrapped to the remaining width.
// Continuation lines are indented to align under the body (after prefix).
// styleLine styles each wrapped line of body (plain text in, styled out).
func prefixWrap(prefix, body string, totalWidth int, styleLine func(string) string) string {
	prefW := lipgloss.Width(prefix)
	budget := totalWidth - prefW
	if budget < 1 {
		budget = 1
	}
	lines := strings.Split(wrapPlain(body, budget), "\n")
	pad := strings.Repeat(" ", prefW)
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		styled := line
		if styleLine != nil {
			styled = styleLine(line)
		}
		if i == 0 {
			out = append(out, prefix+styled)
		} else {
			out = append(out, pad+styled)
		}
	}
	return strings.Join(out, "\n")
}

// collapseHome shortens a $HOME-prefixed path to ~/… for the sidebar footer.
func collapseHome(p string) string {
	if i := strings.Index(p, "/git/"); i >= 0 {
		return "~" + p[i:]
	}
	return p
}
