package tui

// canvas.go — Plan 08e §A1+A2: the v2 canvas compositor.
//
// This file replaces the v1 string-compositing render path (paint.go's
// paintBackground + overlayToasts + the lipgloss.Place full-frame centering)
// with lipgloss v2's NewCanvas + Layer API. Every cell is now owned by the
// canvas — no terminal-default bleed, no manual bg re-emit after each SGR
// reset, no string-splice overlays. The canvas is the render root.
//
// Architecture:
//
//   - composeView() is the single render entry. It builds a NewCanvas(w,h),
//     fills the base with the theme Bg (a base layer with a plain whitespace
//     string styled with Bg — the canvas's own cells default to EmptyCell,
//     which renders as a bare space with no SGR; the base layer paints every
//     cell with the Bg SGR so the reset-after-style trick from paint.go is
//     no longer needed: the canvas owns every cell).
//   - Each pane (sidebar, stream body, footer, composer, splash content)
//     becomes a Layer at its (x, y, z) over the base. The pane's content is
//     still produced by the existing view functions (sidebarView(),
//     composerView(), etc) — they return strings, and a Layer's Draw path
//     parses those strings into cells via uv.StyledString.
//   - Overlays (modals, permission, question, diff, autocomplete, toasts)
//     become top-level Layers at Z=20 (modals) or Z=10 (toasts). The canvas
//     z-sorts the compositor's flattened layer list, so a higher-Z layer
//     paints over a lower one. No more string-splice overlays.
//
// Why this kills the known 08c residuals:
//   - "Trailing dark bar on the composer" — the bubbles-internal style we
//     couldn't reach was visible because the outer paintBackground couldn't
//     fill *behind* the textarea's own frame. On the canvas, the composer
//     renders as a layer over the base Bg fill; any cell the composer doesn't
//     paint is the canvas's base Bg cell, so the bubbles-internal default
//     background is masked.
//   - "Modal over a distorted base" — the v1 centerScreen did a
//     lipgloss.Place(w, h, Center, Center, body) which wrapped the base
//     stream in whitespace padding, potentially corrupting ANSI state. On
//     the canvas, the modal is a layer at the centered (x,y); the stream
//     underneath is untouched.

import (
	"strings"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

// z-ordering for the compositor. Lower draws first (underneath).
const (
	zBase     = 0 // the Bg fill
	zPane     = 1 // sidebar, stream body, footer, composer, dock
	zPopup    = 2 // autocomplete popup (above the composer, below modals)
	zOverlay  = 5 // in-stream cards (subagent, question) — above panes
	zToast    = 10
	zWhichKey = 15 // ctrl+x leader which-key strip (plan 08e §F2) — above toasts, below modals
	zModal    = 20 // modals, permission, question, diff reviewer
)

// streamGutter is the 2-col blank gutter inset on each side of the stream
// column, matching opencode's message column `paddingLeft={2} paddingRight={2}`
// (tui/routes/session/index.tsx:1166). The stream + footer layers are
// positioned at X(streamGutter) and rendered at leftW - 2*streamGutter; the
// gutter cells are painted by the canvas base Bg fill.
const streamGutter = 2

// composeView is the v2 canvas render root, replacing the old renderView +
// paintBackground + overlayToasts string-splice pipeline.
//
// It creates a NewCanvas(w,h), fills every cell with the theme Bg color
// (so the base is opaque Bg, not terminal default — the structural fix for
// the 08c "always paint background" workarounds), then composes each pane
// and overlay as a Layer at its (x,y,z). The compositor handles the z-ordered
// drawing of layers onto the canvas. Every cell is owned by the canvas — no
// terminal-default bleed, no manual bg re-emit, no string-splice overlays.
func (m Model) composeView() string {
	c := m.composeCanvas()
	if c == nil {
		// Pre-first-resize (or non-positive dimensions): fall back to the
		// raw body so something renders during the very first frame.
		return m.bodyContent()
	}
	// Do NOT append iTerm/Sixel OSC here. cursedRenderer parses View content
	// via uv.NewStyledString → cells, which strips ESC and leaves the base64
	// payload as visible garbage. Images are attachment FileParts only.
	return c.Render()
}

// composeCanvas builds and returns the v2 canvas for the current frame, or
// nil when dimensions are non-positive (the caller falls back to bodyContent
// in that case). Exposed so tests can inspect the canvas cells directly
// rather than re-deriving the fill/composite logic.
//
// Plan 20 Layer 4: prefer the reused m.frameCanvas (Clear + redraw) over
// NewCanvas every frame. Tests that never send WindowSizeMsg still get an
// ephemeral canvas so cell inspections keep working.
func (m Model) composeCanvas() *lipgloss.Canvas {
	if m.width <= 0 || m.height <= 0 {
		return nil
	}

	var canvas *lipgloss.Canvas
	if m.frameCanvas != nil && m.frameCanvas.Width() == m.width && m.frameCanvas.Height() == m.height {
		// Layer 4: reuse the frame buffer. Clear() to EmptyCell is required —
		// not just for shorter-layer leak safety, but because SetCell's
		// equality path is cheap only when the prior cell is EmptyCell; skipping
		// Clear() regresses to thousands of allocs/op on scroll.
		m.frameCanvas.Clear()
		canvas = m.frameCanvas
	} else {
		canvas = lipgloss.NewCanvas(m.width, m.height)
	}

	// Fill the base with the theme Bg so every cell is owned. We set each
	// cell directly with a space content and the Bg style — this is the
	// structural replacement for paintBackground's SGR re-emit hack. The
	// canvas's own NewScreenBuffer initializes cells to EmptyCell (space,
	// no style), which renderLine trims as trailing whitespace; by giving
	// each cell an explicit Bg style, every cell renders as a styled
	// space, so the full w×h frame is opaque Bg.
	bgStyle := uv.Style{Bg: m.styles.P.Bg}
	for y := 0; y < m.height; y++ {
		for x := 0; x < m.width; x++ {
			canvas.SetCell(x, y, &uv.Cell{Content: " ", Width: 1, Style: bgStyle})
		}
	}

	// Collect body + overlay layers and draw them in z-order onto the canvas.
	// Full-screen overlays (diff reviewer) skip the body. Floating dialogs
	// (palette, sessions, models, …) keep the session underneath — matching
	// opencode's DialogSelect, which overlays the live stream rather than
	// blanking it. Permission/question footer panels also keep the body
	// (plan 17 §A4).
	modalClassActive := m.modalClassActive()
	var layers []*lipgloss.Layer
	if !modalClassActive {
		for _, l := range m.bodyLayers() {
			if l != nil {
				layers = append(layers, l)
			}
		}
	}
	for _, l := range m.overlayLayers() {
		if l != nil {
			layers = append(layers, l)
		}
	}

	compositor := lipgloss.NewCompositor(layers...)
	compositor.Draw(canvas, canvas.Bounds())

	// Re-fill any cell that ended up without a style after the layers drew.
	// The layers' Draw path clears their bounds to nil before drawing, and
	// lipgloss.Place's whitespace padding produces style-less space cells
	// (treated as EmptyCell by renderLine → trimmed as trailing whitespace,
	// which was the "ragged line width" bug). Re-applying the Bg style to
	// any zero-style cell makes every cell opaque Bg again — the structural
	// "canvas owns every cell" guarantee.
	//
	// Fg-only cells (Foreground set, Bg nil) are NOT IsZero — they were the
	// light-theme "black slab" bug. Fill nil Bg with theme Bg so every glyph
	// owns a surface color even when a call site forgot to pin Background.
	for y := 0; y < m.height; y++ {
		for x := 0; x < m.width; x++ {
			c := canvas.CellAt(x, y)
			if c == nil {
				canvas.SetCell(x, y, &uv.Cell{Content: " ", Width: 1, Style: bgStyle})
				continue
			}
			// A wide grapheme owns the following zero-width cells. Painting
			// those placeholders as spaces shifts all later columns on this row.
			if c.Width == 0 {
				continue
			}
			if c.Style.IsZero() {
				c.Style = bgStyle
				if c.Content == "" || c.Content == " " {
					c.Content = " "
					c.Width = 1
				}
			} else if c.Style.Bg == nil {
				c.Style.Bg = m.styles.P.Bg
			}
		}
	}

	// Splash logo: paint the block-pixel wordmark per-cell onto the canvas
	// (plan 08e §B1 — the native opentui idiom, replacing the v1 string-splice
	// render path). Each glyph cell carries the shimmer Fg and, when the
	// bg-pulse toggle is on (§B2), the breath-tinted Bg. splashContent leaves
	// 5 blank rows at splashTopPad so paintLogoOnCanvas can SetCell the glyph
	// at the same (x0, y0). With --no-anim (§B3) the frame is the static peak
	// frame (logoStatic), freezing the shimmer and bg-pulse for deterministic
	// capture / accessibility.
	if m.screen == ScreenSplash && !modalClassActive && !m.footerPanelActive() {
		x0, y0 := m.splashLogoOrigin()
		frame := m.animFrame
		if m.noAnim {
			frame = logoPeakFrame
		}
		paintLogoOnCanvas(canvas, x0, y0, frame, m.styles.P, m.view.bgPulse && !m.noAnim)
	}

	return canvas
}

// bodyLayers returns the layers for the active screen (splash or session),
// excluding overlays. Each pane is positioned at its (x,y) so the canvas
// composes them at the right place without any string-splice math.
func (m Model) bodyLayers() []*lipgloss.Layer {
	switch m.screen {
	case ScreenSession:
		return m.sessionLayers()
	default:
		return m.splashLayers()
	}
}

// overlayLayers returns the top-level overlay layers (modals, permission,
// question, diff, autocomplete, toasts, which-key). Only one modal-class
// overlay is active at a time; we gate each by its active condition so only
// the visible ones compose. When any modal-class overlay is active the body
// layers are skipped upstream in composeCanvas, matching the v1 renderView
// switch that never rendered the body under a modal.
func (m Model) overlayLayers() []*lipgloss.Layer {
	var layers []*lipgloss.Layer

	// Autocomplete popup: sits just above the composer. Only on session
	// screen (the splash composer doesn't autocomplete). Z below modals so
	// an open modal hides it.
	if ac := m.autocompleteView(); ac != "" && m.screen == ScreenSession {
		layers = append(layers, positionedPopup(ac, m.acPopupX(), m.acPopupY(), zPopup))
	}

	// Plan 08i: peek / lightbox (above panes, below modals).
	if m.peek.open {
		if pv := m.peekView(); pv != "" {
			x, y := m.peekPos()
			z := zOverlay
			if m.peek.lightbox {
				z = zModal - 1 // under true modals but over everything else
			}
			layers = append(layers, lipgloss.NewLayer(pv).X(x).Y(y).Z(z))
		}
	}

	// Plan 08i: tool stage strip above composer (session only).
	if m.screen == ScreenSession {
		sw := m.leftColumnWidth() - 2*streamGutter
		if sw < 20 {
			sw = m.width
		}
		if st := m.toolStageView(sw); st != "" {
			sh := lipgloss.Height(st)
			footerH := m.footerHeight
			if footerH < 1 {
				footerH = lipgloss.Height(m.buildFooter(m.leftColumnWidth()))
			}
			y := m.height - footerH - sh
			if y < 0 {
				y = 0
			}
			layers = append(layers, lipgloss.NewLayer(st).X(streamGutter).Y(y).Z(zOverlay))
		}
	}

	// Which-key overlay (plan 08e §F2): when the ctrl+x leader is armed,
	// show the chord-options strip at the bottom of the screen (above the
	// status bar). Z=15: above toasts, below modals. The overlay is gated
	// on m.leader AND no modal-class overlay or footer panel being active
	// — a modal open during a leader (e.g. ctrl+x then a key that opens a
	// modal) clears the leader in handleLeaderKey, and a pending
	// permission/question intercepts keys before the leader check in
	// Update, so the states are mutually exclusive in practice; the guard
	// is defensive.
	if m.leader && m.modal == modalNone && !m.modalClassActive() && !m.footerPanelActive() {
		if wkv := m.whichKeyView(); wkv != "" {
			layers = append(layers, lipgloss.NewLayer(wkv).
				X(m.whichKeyLayerX()).
				Y(m.whichKeyLayerY()).
				Z(zWhichKey))
		}
	}

	// Modals / blocking overlays. Two placement strategies:
	//
	//  - Floating dialogs (palette, sessions, models, …): card-only layer at
	//    centeredCardPos so the session body stays visible underneath
	//    (opencode DialogSelect).
	//  - Full-screen diff: placed at (0,0); body skipped via modalClassActive.
	//  - Footer panels (permission, question): plan 17 §B1 — bottom of screen
	//    with the stream still visible above. Placed at X(streamGutter) so the
	//    panel surface aligns with the stream (plan 18 §B2) and
	//    Y = m.height - panelH.
	switch {
	case m.pendingPermission() != nil:
		if p := m.permissionView(); p != "" {
			panelH := lipgloss.Height(p)
			y := m.height - panelH
			if y < 0 {
				y = 0
			}
			layers = append(layers, lipgloss.NewLayer(p).X(streamGutter).Y(y).Z(zModal))
		}
	case m.pendingNativeForm() != nil:
		if form := m.nativeFormView(); form != "" {
			y := max(0, m.height-lipgloss.Height(form))
			layers = append(layers, lipgloss.NewLayer(form).X(streamGutter).Y(y).Z(zModal))
		}
	case m.pendingQuestion() != nil:
		if q := m.questionView(); q != "" {
			panelH := lipgloss.Height(q)
			y := m.height - panelH
			if y < 0 {
				y = 0
			}
			layers = append(layers, lipgloss.NewLayer(q).X(streamGutter).Y(y).Z(zModal))
		}
	case m.diff.open:
		// The diff reviewer is full-screen, not centered — it renders at
		// (0,0) covering the whole canvas.
		if d := m.diffView(); d != "" {
			layers = append(layers, lipgloss.NewLayer(d).X(0).Y(0).Z(zModal))
		}
	case m.modal != modalNone:
		// Card-only layer at the centered (x,y) — do NOT use centerScreen's
		// full-frame Place padding, which would paint opaque blank cells over
		// the session (ctrl+p looked like an empty screen).
		panel := m.buildModalPanel().panel
		if panel != "" {
			if x, y, ok := centeredCardPos(m.width, m.height, panel); ok {
				layers = append(layers, lipgloss.NewLayer(panel).X(x).Y(y).Z(zModal))
			} else {
				// Panel larger than the canvas: fall back to a full-frame place.
				layers = append(layers, lipgloss.NewLayer(centerScreen(m.width, m.height, panel)).X(0).Y(0).Z(zModal))
			}
		}
	}

	// Toasts: bottom-right, zToast. Above panes, below modals.
	if t := m.toastOverlayView(); t != "" {
		layers = append(layers, positionedPopup(t, m.toastPopupX(t), m.toastPopupY(t), zToast))
	}

	return layers
}

// modalClassActive reports whether a full-screen overlay is active and the
// session body should be skipped. Only the diff reviewer is full-screen —
// command palette / sessions / models / agents / themes float as a card over
// the live session (opencode DialogSelect). Permission/question stay footer
// panels (footerPanelActive). Used by composeCanvas and the which-key guard.
func (m Model) modalClassActive() bool {
	return m.diff.open
}

// footerPanelActive reports whether a footer-region panel (permission or
// question) is currently active. Plan 17 §A4: these are NOT centered modals
// — opencode renders them as a footer panel with the stream still visible
// above it, so composeCanvas keeps the body layers when only a footer panel
// is up. This is a prerequisite for Workstream B (the footer-panel render of
// permission/question); for now the overlayLayers path still places them at
// (0,0) via centerScreen, but the body is no longer hidden behind them.
func (m Model) footerPanelActive() bool {
	return m.pendingPermission() != nil || m.pendingNativeForm() != nil || m.pendingQuestion() != nil
}

// sessionLayers returns the layers for the session screen: an optional right
// sidebar and a left column (stream body + footer + composer + dock). Each
// is positioned at its (x,y) so the canvas composes them without overlap.
//
// Plan 17 §A1: the stream body and the footer are now SEPARATE layers. The
// stream layer (Y=0, height = screen height - footer height) is the only
// layer that goes through the scroll window, so the footer stays pinned at
// Y=bodyH across every scroll offset. The prior form joined body+footer and
// ran the window over the joined string, which made the footer a suffix of
// the scrollable content — the root cause of bug #1 (composer/status bar
// rode the scroll).
//
// Plan 20: the footer, sidebar, and body are pre-rendered in Update
// (m.footerRendered, m.sidebarRendered, m.bodyLines). sessionLayers just
// windows the body and composites the pre-rendered strings — zero
// lipgloss rendering in View. When the pre-rendered buffers are empty
// (e.g. a test that calls renderView() without going through Update), the
// path falls back to a live render so the output is still correct. The
// fallback is NOT on the hot path — the production Update loop always
// populates the buffers before View is called.
func (m Model) sessionLayers() []*lipgloss.Layer {
	var layers []*lipgloss.Layer

	leftW := m.leftColumnWidth()
	innerW := leftW - 2*streamGutter
	if innerW < 1 {
		innerW = 1
	}
	// Set the stream column's inner width so contentWidth() returns innerW
	// for any View-time reads (e.g. overlay layers that still render). The
	// pre-rendered body/footer were rendered with the same innerW in Update.
	m.streamWidth = innerW

	// Footer: pre-rendered in Update (m.footerRendered). The height is
	// pre-computed (m.footerHeight) so no lipgloss.Height call in View. When
	// the pre-rendered footer is empty (pre-Update fallback), render it live.
	footer := m.footerRendered
	footerH := m.footerHeight
	if footer == "" {
		footer = m.buildFooter(innerW)
		footerH = lipgloss.Height(footer)
	}
	footer = m.frameFooter(footer)
	bodyH := m.height - footerH
	if bodyH < 1 {
		bodyH = 1
	}

	// Body: the pre-rendered m.bodyLines (computed in Update) are windowed
	// via frameStreamLines. When the pre-rendered buffer is empty (pre-Update
	// fallback), render it live so the output is still correct.
	bodyLines := m.bodyLines
	if len(bodyLines) == 0 {
		header := m.styles.Section.Width(innerW).Render(m.sessionTitle(m.cfg.SessionID))
		blocks := m.sessionStreamBlocks(m.cfg.SessionID)
		body := header + "\n\n" + strings.Join(blocks, "\n\n")
		bodyLines = strings.Split(body, "\n")
	}
	stream := m.frameStreamLines(bodyLines, bodyH)
	layers = append(layers, lipgloss.NewLayer(stream).X(streamGutter).Y(0).Z(zPane))

	// Footer layer: pinned at Y=bodyH so it never moves with the scroll. The
	// footer string is unchanged across scroll offsets — the only way the
	// composer/status bar can move is if the footer's own height changes
	// (e.g. the composer grows to a second row), which re-derives bodyH in
	// Update. Positioned at X(streamGutter) so the composer + status bar are
	// inset by the same gutter as the stream (plan 18 §B2).
	layers = append(layers, lipgloss.NewLayer(footer).X(streamGutter).Y(bodyH).Z(zPane))

	// Sidebar: pre-rendered in Update (m.sidebarRendered). Right column,
	// full height. When the pre-rendered sidebar is empty (pre-Update
	// fallback), render it live. Its own layer z-orders above the body's
	// trailing cells (the body is width-restricted to innerW starting at
	// X(streamGutter), so the 2-col right gutter between the stream and the
	// sidebar at X(leftW) is blank base Bg).
	if m.sidebarVisible() {
		sidebar := m.sidebarRendered
		if sidebar == "" {
			sidebar = m.sidebarView()
		}
		layers = append(layers, lipgloss.NewLayer(sidebar).X(leftW).Y(0).Z(zPane))
	}

	return layers
}

// splashLayers returns the layers for the splash screen: wordmark near the
// top, composer pinned near the terminal floor. One full-frame layer; the
// canvas positions it without the v1 lipgloss.Place full-frame-centering hack.
//
// The wordmark itself is NOT in the layer string — splashContent leaves 5
// blank rows at splashTopPad where the logo goes, and composeCanvas paints
// the logo via per-cell SetCell (plan 08e §B1). The string-based logo render
// is retained only for the pre-resize fallback (viewSplash → splashContent
// with w<=0).
func (m Model) splashLayers() []*lipgloss.Layer {
	w, h := m.width, m.height
	if w <= 0 || h <= 0 {
		return nil
	}
	content := m.splashContent(w, h)
	return []*lipgloss.Layer{lipgloss.NewLayer(content).X(0).Y(0).Z(zPane)}
}

// splashTopPad is ~7vh (design/tui splash padding-top), floored to at least 1.
func splashTopPad(h int) int {
	if h <= 0 {
		return 0
	}
	p := h * 7 / 100
	if p < 1 {
		return 1
	}
	return p
}

// splashBottomPad is blank rows under the splash status line. Kept at 1 so the
// splash status isn't clipped by some terminals' last-row scroll quirks;
// session chrome uses sessionBottomMargin=0 (flush floor).
const splashBottomPad = 1

// splashContent builds the splash screen body and pins it to the frame:
// top pad (~7vh) → logo → flexible spacer → composer → hint → status →
// bottom pad. Shared by splashLayers and viewSplash.
//
// Earlier versions vertically centered the whole stack (lipgloss.Place Center);
// adding blanks between logo and composer then barely moved the input on
// screen because centering ate the spacer. Logo stays upper; composer sits
// near the terminal floor.
//
// On the canvas path (w>0) the wordmark rows are blank — paintLogoOnCanvas
// fills them. For the pre-resize fallback (w<=0) the wordmark is plain text.
func (m Model) splashContent(w, h int) string {
	s := m.styles
	if w <= 0 {
		// Pre-first-resize: stack the elements plain (no frame fill).
		return lipgloss.JoinVertical(lipgloss.Center,
			s.Base.Bold(true).Render("opcode42"), "", m.composerView(), "",
			s.Faint.Render("enter send · ctrl+j newline · ctrl+p commands · ctrl+c quit"))
	}

	blank := lipgloss.NewStyle().Width(w).Render("")
	logoRows := make([]string, len(opcode42Glyph))
	for i := range logoRows {
		logoRows[i] = blank
	}

	composer := lipgloss.PlaceHorizontal(w, lipgloss.Center, m.composerView())
	statusLine := m.statusLine()
	if m.err != nil && !m.nativeMode {
		statusLine = m.err.Error()
	}
	status := s.Faint.Width(w).Align(lipgloss.Center).Render(statusLine)
	hint := s.Faint.Width(w).Align(lipgloss.Center).Render("enter send · ctrl+j newline · ctrl+p commands · ctrl+c quit")

	composerBlock := lipgloss.JoinVertical(lipgloss.Left, composer, blank, hint, blank, status)
	topPad := splashTopPad(h)
	logoH := len(opcode42Glyph)
	composerH := lipgloss.Height(composerBlock)
	spacerH := h - topPad - logoH - composerH - splashBottomPad
	if spacerH < 1 {
		spacerH = 1
	}

	parts := make([]string, 0, topPad+logoH+spacerH+composerH+splashBottomPad)
	for i := 0; i < topPad; i++ {
		parts = append(parts, blank)
	}
	parts = append(parts, logoRows...)
	for i := 0; i < spacerH; i++ {
		parts = append(parts, blank)
	}
	parts = append(parts, composer, blank, hint, blank, status)
	for i := 0; i < splashBottomPad; i++ {
		parts = append(parts, blank)
	}
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

// splashLogoOrigin returns the canvas (x0, y0) of the logo's top-left corner,
// matching splashContent so paintLogoOnCanvas lands on the reserved blank
// logo rows (plan 08e §B1).
//
// Horizontal: (w - logoWidth) / 2.
// Vertical: splashTopPad — logo is top-aligned under the ~7vh pad, not centered.
func (m Model) splashLogoOrigin() (int, int) {
	w, h := m.width, m.height
	x0 := (w - logoWidth) / 2
	if x0 < 0 {
		x0 = 0
	}
	y0 := splashTopPad(h)
	return x0, y0
}

// bodyContent returns the unpositioned body string for the pre-resize fallback
// (width/height == 0). It returns whatever the active screen would render,
// without the canvas compositing — matching the v1 guard behavior.
func (m Model) bodyContent() string {
	switch {
	case m.pendingPermission() != nil:
		return m.permissionView()
	case m.pendingNativeForm() != nil:
		return m.nativeFormView()
	case m.pendingQuestion() != nil:
		return m.questionView()
	case m.diff.open:
		return m.diffView()
	case m.modal != modalNone:
		return m.modalView()
	case m.screen == ScreenSession:
		return m.renderSession()
	default:
		return m.viewSplash()
	}
}

// positionedPopup returns a Layer at an explicit (x,y) — used for popups that
// aren't centered (autocomplete above the composer, toasts bottom-right).
func positionedPopup(content string, x, y, z int) *lipgloss.Layer {
	if content == "" {
		return nil
	}
	return lipgloss.NewLayer(content).X(x).Y(y).Z(z)
}

// acPopupX/Y returns the position for the autocomplete popup: just above the
// composer (the composer is the bottom of the footer; the popup sits on top
// of it). X aligns with the stream/composer column (streamGutter), matching
// opencode's autocomplete left = anchor.x.
func (m Model) acPopupX() int { return streamGutter }

func (m Model) acPopupY() int {
	// Plan 08g: composerView already includes the under-box hint row. Do not
	// add statusBarView again or the popup sits one row too high.
	h := 0
	if m.composerVisible() {
		h = lipgloss.Height(m.composerView())
	}
	for _, extra := range []string{
		m.tasksDockView(m.leftColumnWidth()),
		m.subagentFooterView(m.leftColumnWidth()),
		m.ptyPaneView(m.leftColumnWidth()),
	} {
		if extra != "" {
			h += lipgloss.Height(extra)
		}
	}
	y := m.height - h - lipgloss.Height(m.autocompleteView())
	if y < 0 {
		y = 0
	}
	return y
}

// toastPopupX/Y returns the bottom-right position for the toast stack.
// The toast stack is anchored to the bottom-right corner with a small margin.
func (m Model) toastPopupX(content string) int {
	w := lipgloss.Width(content)
	x := m.width - w - 1 // 1-col right margin
	if x < 0 {
		x = 0
	}
	return x
}

func (m Model) toastPopupY(content string) int {
	h := lipgloss.Height(content)
	y := m.height - h - 1 // 1-row bottom margin
	if y < 0 {
		y = 0
	}
	return y
}

// cellAt returns the canvas cell at (x,y) for tests that want to assert on
// per-cell content/style. Returns nil if out of bounds.
func (m Model) cellAt(canvas *lipgloss.Canvas, x, y int) *uv.Cell {
	if canvas == nil {
		return nil
	}
	return canvas.CellAt(x, y)
}
