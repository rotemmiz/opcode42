package tui

import (
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/rotemmiz/opcode42/internal/tui/theme"
)

// renderSession draws the conversation stream for the selected session: a title,
// the message blocks (user/assistant parts → user-turn/prose/thinking/tool-row),
// and the status line, scrolled to the newest content.
//
// This is the pre-resize fallback (the canvas path lives in sessionLayers).
// It composes the body + footer into a single joined string — the join is
// acceptable here because the fallback runs only when m.height <= 0, so the
// scroll math never engages. The production canvas path splits the stream and
// footer into separate layers (plan 17 §A1) so the footer stays pinned across
// scroll.
//
// Plan 20 §6: the footer is pre-rendered in Update (m.footerRendered). The
// fallback path runs only pre-first-resize (m.width <= 0 || m.height <= 0),
// before any Update has called renderFooter — so m.footerRendered is empty
// here and we fall back to a live buildFooter call. This is the rare first-
// frame path; don't over-engineer it.
func (m Model) renderSession() string {
	s := m.styles

	// Optional right sidebar; the stream + composer take the remaining width.
	sidebar := ""
	leftW := m.leftColumnWidth()
	if m.sidebarVisible() {
		sidebar = m.sidebarView() // width == sidebarWidth (pinned by a test)
	}
	innerW := leftW - 2*streamGutter
	if innerW < 1 {
		innerW = 1
	}
	m.streamWidth = innerW // narrows the stream/composer wrap to the gutter-reduced left column

	footer := m.footerRendered
	if footer == "" {
		footer = m.buildFooter(innerW)
	}
	if ac := m.autocompleteView(); ac != "" {
		footer = ac + "\n" + footer // popup sits just above the composer
	}

	sid := m.cfg.SessionID
	header := s.Section.Width(innerW).Render(m.sessionTitle(sid))
	blocks := m.sessionStreamBlocks(sid)
	body := header + "\n\n" + strings.Join(blocks, "\n\n")

	left := m.frame(body, footer)
	// Apply the 2-col gutter on each side of the stream column (plan 18 §B1).
	// Width(leftW) keeps the left column exactly leftW wide so the
	// JoinHorizontal with the sidebar aligns; the padding insets the stream
	// content by streamGutter cols on each side.
	left = lipgloss.NewStyle().Width(leftW).Padding(0, streamGutter).Render(left)
	if sidebar == "" {
		return left
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, left, sidebar)
}

// buildFooter stacks the pinned bottom chrome: the tasks dock, sub-agent strip,
// embedded PTY pane, and composer — bottom-up. Plan 08g folds the old separate
// statusBarView into the composer (mode line + hint row), matching opencode's
// prompt stack (prompt/index.tsx) so the session route has no second chrome
// strip under the prompt. Shared by the canvas path (sessionLayers, plan 17
// §A1) and the pre-resize fallback (renderSession). The autocomplete popup is
// NOT part of this stack — on the canvas it composes as its own overlay layer
// at zPopup, and in the fallback it is prepended by the caller.
//
// sessionBottomMargin blank rows sit under the hint line. 0 pins the
// composer hint flush to the terminal floor (user layout preference).
func (m Model) buildFooter(leftW int) string {
	_ = leftW // width is applied inside composerView via contentWidth/barWidth
	var footerParts []string
	// opencode hides Prompt when session.parentID is set (visible=false).
	if m.composerVisible() {
		footerParts = append(footerParts, m.composerView())
	}
	if dock := m.tasksDockView(leftW); dock != "" {
		footerParts = append([]string{dock}, footerParts...)
	}
	if sf := m.subagentFooterView(leftW); sf != "" {
		footerParts = append([]string{sf}, footerParts...)
	}
	if pty := m.ptyPaneView(leftW); pty != "" {
		footerParts = append([]string{pty}, footerParts...)
	}
	if len(footerParts) == 0 {
		return ""
	}
	out := strings.Join(footerParts, "\n")
	if sessionBottomMargin > 0 {
		w := m.contentWidth()
		if w < 1 {
			w = 1
		}
		blank := lipgloss.NewStyle().Background(m.styles.P.Bg).Width(w).Render("")
		for i := 0; i < sessionBottomMargin; i++ {
			out += "\n" + blank
		}
	}
	return out
}

// sessionBottomMargin is blank rows under the composer hint line. 0 keeps the
// session prompt flush with the terminal floor.
const sessionBottomMargin = 0

// cachedSidebar was the plan-19 sidebar string cache. Removed in plan 20:
// the sidebar is now pre-rendered in Update (m.sidebarRendered) and
// sessionLayers reads the pre-rendered string directly — no View-time
// rendering.

// sessionStreamBlocks builds the chat-stream block list for a session: the
// per-message blocks (user/assistant parts) followed by the in-stream
// answered-question cards (plan 08e §E4, plan 17 §B6). Plan 17 §B6 drops the
// pending-question in-stream card — opencode has no pending card
// (run/tool.ts:827-829 scrollQuestionStart returns ""); the blocking footer
// panel is the only pending-question affordance. Finalized questions
// (answered or skipped) are appended as collapsed cards that stay in the
// history. Shared by renderSession (the pre-resize fallback / test path) and
// sessionLayers (the v2 canvas path).
func (m Model) sessionStreamBlocks(sid string) []string {
	var blocks []string
	for _, msg := range m.store.messages[sid] {
		if b := m.renderMessage(msg, m.store.parts[msg.ID]); b != "" {
			blocks = append(blocks, b)
		}
	}
	// Answered/skipped question cards (plan 08e §E4): collapsed cards that
	// stay in the history so the question is visible in the conversation
	// record, not just a transient modal.
	for _, aq := range m.store.answeredQuestions[sid] {
		if c := m.answeredQuestionCardView(aq); c != "" {
			blocks = append(blocks, c)
		}
	}
	return blocks
}

func (m Model) sessionTitle(sid string) string {
	for _, ss := range m.store.sessions {
		if ss.ID == sid && ss.Title != "" {
			return ss.Title
		}
	}
	return "session " + sid
}

// cachedBodyLines was the plan-19 pre-split body line cache. Removed in
// plan 20: the body is now pre-rendered in Update (m.bodyLines) and
// sessionLayers windows the pre-rendered lines directly via
// frameStreamLines — no View-time rendering.

// renderMessage renders one message's parts into stacked blocks.
func (m Model) renderMessage(msg Message, parts []Part) string {
	var out []string
	sawCompaction := false
	for _, p := range parts {
		switch p.Type {
		case "text":
			txt := strings.TrimRight(p.Text, "\n")
			if txt == "" {
				continue
			}
			if msg.Role == "user" {
				out = append(out, m.userTurn(txt))
			} else {
				// Use the incremental streaming cache (plan 17 §D3) so a
				// growing assistant text part only re-renders its trailing
				// streaming block, not the whole part.
				out = append(out, m.prosePart(p))
			}
		case "reasoning":
			// Plan 17 §D1: reasoning is ALWAYS rendered (opencode full-TUI
			// showThinking = createMemo(() => true), index.tsx:254). In
			// hide mode (default) only the 1-line header shows; in show
			// mode (or with expandedThinking flipped in hide mode) the
			// body renders too. Empty text is still skipped — there's
			// nothing to display.
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			out = append(out, m.renderReasoning(p))
		case "tool":
			if m.view.hideTools {
				continue
			}
			out = append(out, m.toolRow(p))
		case "file":
			// Plan 08e §E2: image file parts render inline (Sixel/iTerm2)
			// when viewState.images is on and a terminal capability is
			// advertised; otherwise a placeholder glyph. Non-image file parts
			// render as a chip (filename + mime) so they're still visible in
			// the conversation record. renderImagePart handles both paths.
			if strings.HasPrefix(p.Mime, "image/") {
				out = append(out, m.renderImagePart(p))
			} else {
				out = append(out, m.fileChip(p))
			}
		case "compaction":
			// Plan 08f G.19 / §M.3: top-bordered "Compaction" divider that
			// separates pre-compaction history from the continuation
			// (opencode routes/session/index.tsx:1442-1450). opencode only
			// renders this inside UserMessage and takes the first match —
			// skip non-user roles and emit at most one divider per message.
			if msg.Role != "user" || sawCompaction {
				continue
			}
			sawCompaction = true
			out = append(out, m.compactionDivider())
		}
	}
	// Surface an assistant turn's error (auth, overflow, rate limit, …) — never
	// swallow it; an errored turn often has no text parts at all.
	if msg.Error != nil {
		out = append(out, m.errorLine(msg.Error))
	}
	return strings.Join(out, "\n")
}

// errorLine renders an assistant error in red.
func (m Model) errorLine(e *MsgError) string {
	return m.styles.Ink(m.styles.P.Red).Width(m.contentWidth()).
		Render("⚠ " + e.Name + ": " + e.text())
}

// userTurn renders a user prompt with the design's blue left accent bar.
func (m Model) userTurn(text string) string {
	bar := lipgloss.NewStyle().
		Border(lipgloss.ThickBorder(), false, false, false, true).
		BorderForeground(m.styles.P.Blue).
		PaddingLeft(1).
		Width(m.barWidth()) // -1: the left border renders outside Width
	return bar.Render(m.styles.Base.Render(text))
}

// compactionDivider renders the top-bordered "Compaction" marker that
// separates pre-compaction history from the post-compaction continuation
// (plan 08f G.19; opencode index.tsx:1442-1450 — border=["top"],
// title=" Compaction ", borderColor=theme.borderActive).
func (m Model) compactionDivider() string {
	w := m.contentWidth()
	if w < 1 {
		w = 1
	}
	const title = " Compaction "
	titleW := lipgloss.Width(title)
	rule := lipgloss.NormalBorder().Top
	ink := m.styles.Ink(m.styles.P.BorderActive)
	if titleW >= w {
		return ink.Render(truncate(title, w))
	}
	left := (w - titleW) / 2
	right := w - titleW - left
	line := strings.Repeat(rule, left) + title + strings.Repeat(rule, right)
	return ink.Render(line)
}

// assistantPadLeft is the left inset for LLM prose in the transcript
// (opencode TextPart paddingLeft={3} in routes/session/index.tsx).
const assistantPadLeft = 3

// assistantInnerWidth is the markdown wrap width inside the left inset.
func (m Model) assistantInnerWidth() int {
	w := m.contentWidth() - assistantPadLeft
	if w < 1 {
		return 1
	}
	return w
}

// insetAssistant applies a left margin inside the stream wrap budget:
// markdown is rendered at contentWidth−pad, then lipgloss PaddingLeft(pad)
// + Width(contentWidth) owns the leading cells. Never prefix spaces onto
// already width-filled lines — that overflows and fights list/code indents.
func (m Model) insetAssistant(block string) string {
	if assistantPadLeft <= 0 || block == "" {
		return block
	}
	cw := m.contentWidth()
	if cw < 1 {
		cw = 1
	}
	return lipgloss.NewStyle().
		Background(m.styles.P.Bg).
		PaddingLeft(assistantPadLeft).
		Width(cw).
		Render(block)
}

// prose renders assistant text as styled markdown via glamour (plan 08c M4).
// The glamour render is theme-driven (colors from m.styles.P.Markdown) and
// cached so repeated frame renders are free. The full-text cache (renderMarkdown)
// is used here for one-off / non-streaming renders; streaming parts should use
// prosePart to get the incremental per-block cache (plan 17 §D3). Background
// fill is handled inside the markdown renderer (markdown.go).
func (m Model) prose(text string) string {
	return m.insetAssistant(m.renderMarkdownAt(text, m.assistantInnerWidth()))
}

// prosePart renders an assistant text part using the incremental streaming
// cache when the part has an ID (plan 17 §D3). The trailing streaming block
// re-renders each frame; stable blocks serve from the per-block cache.
func (m Model) prosePart(p Part) string {
	return m.insetAssistant(m.renderMarkdownStreamingAt(p.ID, p.Text, m.assistantInnerWidth()))
}

// renderReasoning renders one reasoning part following opencode's full-TUI
// ReasoningPart (tui/routes/session/index.tsx:1572-1632) + ReasoningHeader
// (index.tsx:1635-1677). The part's Time.End signals "done" (the streaming
// spinner vs static header flip); reasoningSummary extracts a `**Title**`
// prefix from the body to drive the header label.
//
// Two display modes mirror opencode's ThinkingMode (tui/context/thinking.ts):
//
//	hideThinking == false  → "show" mode: header + body always render.
//	hideThinking == true   → "hide" mode: header only; the body renders only
//	                        when expandedThinking is also true (opencode's
//	                        per-part `expanded` signal, index.tsx:1577).
//
// While streaming (Time.End == 0) the header carries a spinner with the
// "Thinking" / "Thinking: <title>" label (index.tsx:1650-1654); when done
// (Time.End != 0) the header is a static "+ Thought: <title> · <duration>"
// (index.tsx:1655-1674). The duration uses opencode's Locale.duration format
// (util/locale.ts:39-59): "<n>ms" / "<s.s>s" / "<m>m <s>s" / "<h>h <m>m" / …
//
// [REDACTED] (OpenRouter encrypted-reasoning placeholder) is stripped from the
// body before rendering (index.tsx:1582, run/entry.body.ts:62).
//
// Toggle keybinds (plan 17 §D1): ctrl+x r flips hideThinking; ctrl+x f flips
// expandedThinking (only meaningful in hide mode).
func (m Model) renderReasoning(p Part) string {
	s := m.styles
	cw := m.contentWidth()

	// [REDACTED] stripping (plan 17 §D5; opencode index.tsx:1582,
	// run/entry.body.ts:62). OpenRouter encrypts some reasoning blocks; the
	// placeholder would render as literal noise so drop it.
	content := strings.ReplaceAll(p.Text, "[REDACTED]", "")
	content = strings.TrimSpace(content)

	// reasoningSummary (opencode thinking.ts:12-17): a leading `**Title**`
	// block (followed by a blank line or end of text) is disclosure metadata
	// and is rendered as the header label, independent from the body.
	title, body := reasoningSummary(content)

	// Header style: open in show mode OR (hide mode + expanded); closed in
	// hide mode + collapsed. opencode's ReasoningHeader renders "+ Thought"
	// when closed and "- Thought" when open (index.tsx:1657-1659); Opcode42
	// keeps the same "+ Thought" prefix in both states for visual stability
	// (the open/closed affordance is conveyed by the body being present).
	open := !m.view.hideThinking || m.view.expandedThinking

	// Header label: spinner while streaming, static text when done.
	// Long titles wrap — no ellipsis in the chat stream.
	var header string
	if !p.Time.Done() {
		// Streaming: gradient-scanner "Thinking" or "Thinking: <title>"
		// (index.tsx:1650-1654). The scanner runs on the animTick infra
		// (spinner.go); the glyph is a braille frame driven by m.animFrame.
		label := "Thinking"
		if title != "" {
			label = "Thinking: " + title
		}
		frame := spinnerFrames[m.animFrame%len(spinnerFrames)]
		spin := s.Ink(s.P.Amber).Render(frame)
		prefix := spin + s.SpaceOn(s.P.Bg)
		budget := cw - lipgloss.Width(prefix)
		if budget < 1 {
			budget = 1
		}
		labelLines := strings.Split(wrapPlain(label, budget), "\n")
		pad := strings.Repeat(" ", lipgloss.Width(prefix))
		var parts []string
		for i, line := range labelLines {
			var styled string
			if len(labelLines) == 1 {
				styled = scannerFrame(line, m.animFrame, s.P)
			} else {
				styled = s.Ink(s.P.Amber).Render(line)
			}
			if i == 0 {
				parts = append(parts, prefix+styled)
			} else {
				parts = append(parts, pad+styled)
			}
		}
		header = strings.Join(parts, "\n")
	} else {
		// Done: static "+ Thought: <title> · <duration>" (index.tsx:1655-1674).
		// Duration uses Locale.duration (util/locale.ts:39-59).
		hdr := "+ Thought"
		if title != "" {
			hdr += ": " + title
		}
		if d := formatDuration(p.Time.Duration()); d != "" {
			hdr += " · " + d
		}
		budget := cw
		if budget < 1 {
			budget = 1
		}
		header = s.Ink(s.P.Amber).Width(budget).Render(hdr)
	}

	// Body: only when open AND there's a body to render. In show mode the
	// body always shows; in hide mode it shows only when expanded. opencode
	// renders the body as muted markdown (theme.textMuted, index.tsx:1626);
	// we use the Faint style (FgFaint tier) over the rendered markdown to
	// match run/scrollback.shared.ts:53-58.
	if !open || body == "" {
		return header
	}
	rendered := m.renderReasoningBody(p, body, cw)
	return header + "\n" + rendered
}

// renderReasoningBody renders the markdown body of a reasoning part in the
// muted reasoning style (FgFaint color, matching opencode's theme.textMuted on
// index.tsx:1626 + run/scrollback.shared.ts:53-58). The incremental markdown
// cache (markdown.go) keys on (partID, stableBlockCount, width, theme) so
// streaming deltas only re-render the trailing partial block (plan 17 §D3).
func (m Model) renderReasoningBody(p Part, body string, cw int) string {
	inner := cw - assistantPadLeft
	if inner < 1 {
		inner = 1
	}
	rendered := m.renderMarkdownStreamingAt(p.ID, body, inner)
	// Apply the muted reasoning style: the Faint tier color over the rendered
	// markdown. glamour's own ANSI spans are left intact (they carry the
	// theme's markdown colors); we wrap the whole block in a Faint-styled
	// lipgloss render so lipgloss re-applies FgFaint across the spans.
	//
	// Note: lipgloss does not push a foreground through ANSI reset spans, so
	// this primarily affects plain-text runs (no explicit colour) — which is
	// the bulk of reasoning prose. Styled runs (headings, code, links) keep
	// their markdown palette colours, matching opencode where the body uses
	// theme.textMuted as the base and syntax styles still colour code spans.
	muted := m.styles.Faint.Width(inner).Render(rendered)
	return m.insetAssistant(muted)
}

// reasoningSummary mirrors opencode's thinking.ts:12-17 — extracts a leading
// `**Title**` block (followed by a blank line or end of text) as the header
// label and returns the remaining body. Returns ("", content) when no titled
// summary is present.
//
// OpenAI's Responses API surfaces reasoning summaries that start with a
// bolded title block: "**Inspecting PR workflow**\n\n<body>". The title is
// disclosure metadata the TUI styles independently from the markdown body.
func reasoningSummary(text string) (title, body string) {
	const marker = "**"
	if !strings.HasPrefix(text, marker) {
		return "", text
	}
	rest := text[len(marker):]
	end := strings.Index(rest, marker)
	if end < 0 {
		return "", text
	}
	title = strings.TrimSpace(rest[:end])
	after := rest[end+len(marker):]
	// The marker must be followed by a blank line or end-of-text; otherwise
	// it's not a real title block (e.g. "**bold** mid-sentence").
	if after != "" && !strings.HasPrefix(after, "\n\n") && after != "\n" {
		// not a disclosure title — treat the whole text as body.
		return "", text
	}
	body = strings.TrimSpace(after)
	return title, body
}

// toolRow is defined in toolrender.go (plan 08c M7): per-tool headers,
// collapsible output panels, and todo-list rendering.

func (m Model) contentWidth() int {
	w := m.streamWidth // set when a sidebar narrows the stream column
	if w == 0 {
		w = m.width
	}
	return w
}

// barWidth is the Width() passed to an accent-bar lipgloss style (left
// ThickBorder) so the rendered block fits in contentWidth. Under lipgloss v2,
// Width includes the border column (see sidebar Width(sidebarWidth) comment),
// so this is contentWidth-1 only when we still reserve one column the way the
// pre-v2 helpers did — kept for userTurn/composer parity with existing tests.
func (m Model) barWidth() int {
	if w := m.contentWidth() - 1; w > 0 {
		return w
	}
	return 1
}

// composerView renders the opencode-shaped prompt stack (plan 08g / 08f §II.3.d):
//
//	[optional paste/file/shell chips]
//	┌ elevated surface (BgElev) + left accent ─────────
//	│  paddingTop=1, paddingLeft/Right=2
//	│  textarea
//	│  (blank)
//	│  mode line: agent · model provider · variant
//	└────────────────────────────────────────────────
//	  hint/status row (flush under the box): cwd left · usage|tab + ctrl+p
//
// Folding the former statusBarView into this stack is what makes the empty
// composer read as a tall input bar (opencode prompt/index.tsx:1340-1675).
func (m Model) composerView() string {
	s := m.styles
	accent := s.P.Blue
	if m.shellMode {
		accent = s.P.Red
	}

	var above []string
	if len(m.pasteParts) > 0 {
		chips := make([]string, 0, len(m.pasteParts))
		for _, p := range m.pasteParts {
			chips = append(chips, s.Dim.Render(pasteSummaryLabel(p)))
		}
		above = append(above, strings.Join(chips, s.SpaceOn(s.P.Bg)))
	}
	if len(m.pendingFiles) > 0 {
		chips := make([]string, 0, len(m.pendingFiles))
		for i, f := range m.pendingFiles {
			label := f.Filename
			if strings.HasPrefix(f.Mime, "image/") {
				label = "Image " + humanInt(i+1)
			}
			chips = append(chips, s.Dim.Render("["+label+"]"))
		}
		above = append(above, strings.Join(chips, s.SpaceOn(s.P.Bg)))
	}
	if m.shellMode {
		above = append(above, s.Ink(s.P.Red).Render("! shell — enter run · esc cancel"))
	}

	innerW := m.composerInnerWidth()
	mode := m.composerModeLine(innerW)
	body := m.input.View()
	if mode != "" {
		// opencode mode row has paddingTop=1 (prompt/index.tsx:1437).
		body = body + "\n\n" + mode
	}

	// paddingTop=1, paddingLeft/Right=2 — opencode prompt/index.tsx:1356-1362.
	boxStyle := lipgloss.NewStyle().
		Border(lipgloss.ThickBorder(), false, false, false, true).
		BorderForeground(accent).
		BorderBackground(s.P.BgElev).
		Background(s.P.BgElev).
		Padding(1, 2, 0, 2)
	// Only pin Width once the terminal size is known. Pre-resize (barWidth==1)
	// would otherwise wrap the mode line one rune per row.
	if bw := m.barWidth(); bw > 5 {
		boxStyle = boxStyle.Width(bw)
	}
	box := boxStyle.Render(body)

	hintW := m.contentWidth()
	if hintW < 1 {
		hintW = 80
	}
	hint := m.composerHintLine(hintW)
	parts := append([]string{}, above...)
	parts = append(parts, box)
	// Session only: one blank between the elevated box and the status bar so
	// they read as two bands. Splash builds its own spacer under composerView.
	if m.screen == ScreenSession {
		blank := lipgloss.NewStyle().Background(s.P.Bg).Width(hintW).Render("")
		parts = append(parts, blank)
	}
	parts = append(parts, hint)
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

// composerInnerWidth is the textarea/mode-line wrap width inside the elevated
// box. lipgloss v2 Width includes the left border column, so:
//
//	inner = barWidth - 1 (border) - 2 (padL) - 2 (padR) = barWidth - 5
func (m Model) composerInnerWidth() int {
	w := m.barWidth() - 5
	if w < 1 {
		return 1
	}
	return w
}

// composerModeLine is the in-box agent/model row (opencode prompt/index.tsx:1437-1477).
// Plan 08h H4: always show model · provider[ · variant] when known, else a dim
// "no model" placeholder so the line is never just the agent name.
func (m Model) composerModeLine(width int) string {
	s := m.styles
	elev := s.P.BgElev
	base := s.Base.Background(elev)
	dim := s.Dim.Background(elev)
	faint := s.Faint.Background(elev)
	mode := s.InkOn(m.modeColor(s.P), elev).Bold(true).Render(m.modeName())
	left := mode
	if !m.shellMode {
		if m.model.ok() {
			left += faint.Render(" · ") + base.Render(m.model.Model)
			if m.model.Provider != "" {
				// Space must own elev; bare " " → stream-Bg white gap on the mode line.
				left += s.SpaceOn(elev) + faint.Render(m.model.Provider)
			}
			// Variant sits to the right of the provider (opencode
			// prompt/index.tsx:1458-1464): muted · + bold amber name.
			if v := m.displayVariant(); v != "" {
				left += faint.Render(" · ") +
					s.InkOn(s.P.Amber, elev).Bold(true).Render(v)
			}
		} else {
			left += faint.Render(" · ") + dim.Render("no model")
		}
	}
	if !m.sidebarVisible() {
		left += m.renderNativeBuildBadge(elev)
	}
	if width < 8 {
		return left
	}
	return lipgloss.NewStyle().Background(elev).Width(width).Render(left)
}

func (m Model) renderNativeBuildBadge(background theme.Color) string {
	badge := m.nativeBuildBadge()
	if badge == "" {
		return ""
	}
	ink := m.styles.P.Cyan
	if m.conn == Reconnecting {
		ink = m.styles.P.Amber
	}
	return m.styles.InkOn(ink, background).Render("  " + badge)
}

// composerHintLine is the row under the elevated box (opencode prompt status
// line, prompt/index.tsx:1506-1675): busy/exit/cwd on the left; usage XOR
// "tab agents", always "ctrl+p commands" on the right (shell: esc exit).
// Idle session shows the workspace path on the left (prompt/index.tsx:1642-1648)
// so the stack reads as composer + bottom bar with no gap.
//
// Splash logo shimmer also sets animating() true — that must NOT steal this
// row (plan 08g). Only session-screen animation (in-flight turn) shows the
// thinking spinner here.
func (m Model) composerHintLine(width int) string {
	s := m.styles
	var left, right string

	switch {
	case m.exiting:
		left = s.Faint.Render("press ctrl+c again to exit")
	case m.shellMode:
		right = s.Base.Render("esc") + s.SpaceOn(s.P.Bg) + s.Faint.Render("exit shell mode")
	default:
		busy := m.animating()
		if m.nativeMode {
			busy = m.nativeSessionBusy()
		}
		if m.screen == ScreenSession && busy {
			frame := spinnerFrames[m.animFrame%len(spinnerFrames)]
			spinGlyph := s.Ink(s.P.Accent()).Render(frame)
			left = spinGlyph + s.SpaceOn(s.P.Bg) + scannerFrame("thinking…", m.animFrame, s.P)
			left += s.Faint.Render("  ") + s.Base.Render("esc") + s.SpaceOn(s.P.Bg) + s.Faint.Render("interrupt")
		} else if m.screen == ScreenSession && m.cfg.SessionID != "" {
			// opencode prompt/index.tsx:1642-1648 — muted cwd under the box.
			if dir := m.promptDirectory(); dir != "" {
				left = s.Faint.Render(dir)
			}
		}
		if chip := m.usageChip(); chip != "" {
			right = s.Dim.Render(chip)
		} else {
			right = s.Base.Render("tab") + s.SpaceOn(s.P.Bg) + s.Faint.Render("agents")
		}
		right += s.Faint.Render("  ") + s.Base.Render("ctrl+p") + s.SpaceOn(s.P.Bg) + s.Faint.Render("commands")
		if _, ok := m.imageToShow(); ok {
			left = s.Ink(s.P.Amber).Render("image attached") + s.Faint.Render("  ") + left
		}
	}

	if width < 1 {
		width = 1
	}
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		if right != "" {
			return lipgloss.NewStyle().Background(s.P.Bg).Width(width).Render(right)
		}
		return lipgloss.NewStyle().Background(s.P.Bg).Width(width).Render(left)
	}
	return left + strings.Repeat(s.SpaceOn(s.P.Bg), gap) + right
}

// promptDirectory is the workspace path shown on the idle session hint row
// (opencode location()?.directory ?? paths.cwd). Prefer the open session's
// directory when set.
func (m Model) promptDirectory() string {
	if ss := m.currentSession(); ss != nil && ss.Directory != "" {
		return ss.Directory
	}
	return m.cfg.Directory
}

// composerBackground is the surface background the composer paints — opencode's
// "surface" token (a semi-opaque fade), here the solid BgElev. Exposed so a
// test can assert the composer owns an elevated surface distinct from the
// status bar (plan 17 §F1/F3) without relying on ANSI color emission (lipgloss
// emits no escapes in the no-TTY test environment).
func (m Model) composerBackground() theme.Color { return m.styles.P.BgElev }

// statusLine is the bottom status: connection state plus the active model.
func (m Model) statusLine() string {
	return m.status + " · " + m.model.label()
}

// frame tail-scrolls body to the lines that fit above footer and pins footer to
// the bottom (padding a short body so the composer/status bar stay anchored).
//
// This is the pre-resize fallback join: it returns the body + footer as a
// single joined string. The canvas path (sessionLayers, plan 17 §A1) does NOT
// use this join — it composes the stream and footer as separate layers so the
// footer stays pinned across scroll (the join is the original root cause of
// bug #1: the scroll math treated the footer as a suffix of the body). frame is
// retained for the fallback path and for direct callers that want the joined
// form (e.g. tests).
//
// The clamp/window math lives in the scrollregion package (plan 08e §A3): the
// Region is tail-anchored (0 == live tail), and Window both clamps the offset
// against [0, MaxOffset] and pads a short body so the footer stays pinned to
// the bottom row.
func (m Model) frame(body, footer string) string {
	if m.height <= 0 {
		return body + "\n" + footer
	}
	avail := m.height - lipgloss.Height(footer)
	if avail < 1 {
		avail = 1
	}
	lines := m.scroll.Window(strings.Split(body, "\n"), avail)
	return strings.Join(lines, "\n") + "\n" + footer
}

// frameStreamLines windows the pre-split body lines to the stream height
// (plan 20 §4). It takes the pre-rendered []string from m.bodyLines
// (computed in Update) and windows it via scrollregion.Window, which both
// clamps the offset and pads a short body so the stream region is always
// exactly bodyH rows.
func (m Model) frameStreamLines(lines []string, bodyH int) string {
	if bodyH <= 0 {
		return strings.Join(lines, "\n")
	}
	windowed := m.scroll.Window(lines, bodyH)
	return strings.Join(windowed, "\n")
}

// frameFooter returns the footer unchanged. The split exists to name the
// layer roles in sessionLayers (plan 17 §A1) — the footer is the pinned layer
// at Y=bodyH and never goes through the scroll window.
func (m Model) frameFooter(footer string) string { return footer }

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// centerScreen places body in the middle of a width×height screen, returning it
// unplaced when either dimension is still zero (pre-first-resize). Shared by the
// full-screen overlays (modals, diff reviewer, prompts).
func centerScreen(width, height int, body string) string {
	if width == 0 || height == 0 {
		return body
	}
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, body)
}

// centeredCardPos returns the (x, y) layer position that centers a card of the
// given content within a width×height canvas, mirroring lipgloss.Place's Center
// math without producing a full-screen padded string. Used by overlayLayers
// (plan 17 §A4) to place footer-panel cards (permission/question) as card-only
// layers — so the blank padding of a full-screen Place doesn't paint over the
// body layer at z=1. Returns ok=false when either dimension is zero or the card
// is larger than the canvas (caller falls back to 0,0).
func centeredCardPos(width, height int, card string) (x, y int, ok bool) {
	if width == 0 || height == 0 {
		return 0, 0, false
	}
	cw, ch := lipgloss.Width(card), lipgloss.Height(card)
	if cw > width || ch > height {
		return 0, 0, false
	}
	x = (width - cw) / 2
	y = (height - ch) / 2
	return x, y, true
}

// windowAround returns the [start,end) slice of count rows that fits height
// lines with sel kept roughly centered; the whole range when it already fits.
func windowAround(sel, count, height int) (int, int) {
	if count <= height {
		return 0, count
	}
	start := sel - height/2
	if start < 0 {
		start = 0
	}
	if hi := count - height; start > hi {
		start = hi
	}
	return start, start + height
}

// windowFrom returns the [start,end) slice of count rows starting at offset off
// (clamped so the last line can reach the bottom), fitting height lines — the
// top-anchored counterpart to windowAround, for scroll offsets.
func windowFrom(off, count, height int) (int, int) {
	maxOff := count - height
	if maxOff < 0 {
		maxOff = 0
	}
	if off > maxOff {
		off = maxOff
	}
	if off < 0 {
		off = 0
	}
	end := off + height
	if end > count {
		end = count
	}
	return off, end
}

// windowFromAnchor returns [start,end) beginning at off without pulling the
// window back to fill the viewport. Used by the diff patch pane so "scroll to
// first change" can leave empty rows below a short remaining patch — windowFrom
// would clamp off→0 whenever count < height and undo the focus.
func windowFromAnchor(off, count, height int) (int, int) {
	if count <= 0 || height <= 0 {
		return 0, 0
	}
	if off < 0 {
		off = 0
	}
	if off >= count {
		off = count - 1
	}
	end := off + height
	if end > count {
		end = count
	}
	return off, end
}

// renderFooter pre-renders the footer string and computes its height,
// storing both on the Model (plan 20 §2). Called from rerender() after any
// footer-affecting mutation. sessionLayers reads m.footerRendered and
// m.footerHeight directly — zero lipgloss renders in View.
func (m Model) renderFooter() Model {
	innerW := m.leftColumnWidth() - 2*streamGutter
	if innerW < 1 {
		innerW = 1
	}
	m.streamWidth = innerW
	m.footerRendered = m.buildFooter(innerW)
	m.footerHeight = lipgloss.Height(m.footerRendered)
	return m
}

// renderBodyLines pre-renders the conversation stream body as individual
// lines (plan 20 §4), storing the result on m.bodyLines. sessionLayers
// windows this via frameStreamLines — zero rendering in View. The
// streamWidth is set so contentWidth() returns innerW for this render pass.
func (m Model) renderBodyLines() Model {
	sid := m.cfg.SessionID
	innerW := m.leftColumnWidth() - 2*streamGutter
	if innerW < 1 {
		innerW = 1
	}
	m.streamWidth = innerW
	header := m.styles.Section.Width(innerW).Render(m.sessionTitle(sid))
	blocks := m.sessionStreamBlocks(sid)
	body := header + "\n\n" + strings.Join(blocks, "\n\n")
	m.bodyLines = strings.Split(body, "\n")
	return m
}

// rerenderFull recomputes all pre-rendered strings after a state change
// (plan 20 §7). Called from Update after any mutation that affects the
// rendered output: store change, theme switch, width change, view toggle,
// session switch, history ingest. This is the single re-render point —
// much easier to maintain than 30+ version-counter bump sites.
//
// The footer/sidebar/body pre-render is scoped to the session screen; the
// splash screen renders live via splashLayers (no pre-rendered strings).
// The streamWidth is set by renderFooter/renderBodyLines to the gutter-
// reduced inner width; the splash needs the full width, so we skip the
// pre-render on ScreenSplash to avoid clobbering resizeComposer's width.
func (m Model) rerenderFull() Model {
	m = m.recomputeChildStatuses()
	m.animatingCache = m.computeAnimating()
	if m.width > 0 && m.height > 0 && m.screen == ScreenSession {
		m = m.renderFooter()
		m.sidebarRendered = m.sidebarView()
		m = m.renderBodyLines()
	}
	return m
}

// rerenderChrome recomputes the chrome (footer + sidebar) + derived state
// (childStatus + animating) WITHOUT re-rendering the body (plan 20 §7).
// Used by the animTickMsg handler: the spinner advances (footer + sidebar)
// but the body content is unchanged between ticks, so the body rebuild is
// skipped. If the body render is still needed (e.g. a reasoning header
// spinner is in the body), a subsequent store change will trigger a full
// rerender.
//
// Like rerenderFull, the footer/sidebar pre-render is scoped to the session
// screen; the splash renders live.
func (m Model) rerenderChrome() Model {
	m = m.recomputeChildStatuses()
	m.animatingCache = m.computeAnimating()
	if m.width > 0 && m.height > 0 && m.screen == ScreenSession {
		m = m.renderFooter()
		m.sidebarRendered = m.sidebarView()
	}
	return m
}

// rerenderFooter recomputes only the composer/status footer (plan 20 §7 —
// "Composer keypress/paste → footer"). Skips body, sidebar, childStatus,
// and animating: none of those change when the user types, and rebuilding
// them on every backspace was the multi-keystroke lag on long sessions.
func (m Model) rerenderFooter() Model {
	if m.width > 0 && m.height > 0 && m.screen == ScreenSession {
		m = m.renderFooter()
	}
	return m
}
