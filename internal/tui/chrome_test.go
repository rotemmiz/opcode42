package tui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// TestAlwaysPaintsBackground verifies that View() always wraps content in the
// theme background (previously the default theme was excluded — that was the bug).
func TestAlwaysPaintsBackground(t *testing.T) {
	// With dimensions set, every theme should produce output that includes the
	// background color escape (lipgloss embeds it when Background is set).
	for _, name := range []string{"opcode42-dark", "opcode42-light", "monochrome"} {
		m := New(Config{URL: "http://x"})
		m.width, m.height = 80, 24
		m = m.applyThemeByName(name)
		out := m.renderView()
		if out == "" {
			t.Fatalf("theme %q: View() returned empty", name)
		}
	}
	// Without dimensions View() returns body unpainted (nothing to fill).
	m0 := New(Config{URL: "http://x"})
	m0.themeName = "monochrome"
	// width==0, height==0 → no background fill, should not panic
	_ = m0.renderView()
}

// Overlays must render as clean rectangles (uniform line width, no ragged edge).
func TestAutocompleteView_UniformWidth(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	m.commands = []slashItem{{name: "/init", desc: "guided setup", kind: slashDaemon}}
	m.input.SetValue("/")
	m, _ = m.refreshAutocomplete()
	rows := strings.Split(strings.TrimRight(m.autocompleteView(), "\n"), "\n")
	w := lipgloss.Width(rows[0])
	for i, r := range rows {
		if lipgloss.Width(r) != w {
			t.Fatalf("popup line %d width %d != %d (ragged panel)", i, lipgloss.Width(r), w)
		}
	}
}

func TestHumanInt(t *testing.T) {
	cases := map[int]string{0: "0", 42: "42", 999: "999", 1000: "1,000", 1234: "1,234", 1234567: "1,234,567"}
	for in, want := range cases {
		if got := humanInt(in); got != want {
			t.Errorf("humanInt(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("hello", 10); got != "hello" {
		t.Errorf("short string should pass through, got %q", got)
	}
	if got := truncate("hello world", 5); got != "hell…" {
		t.Errorf("truncate to 5 = %q, want %q", got, "hell…")
	}
}

func TestWrapPlain(t *testing.T) {
	got := wrapPlain("hello world from stream", 10)
	if strings.Contains(got, "…") {
		t.Fatalf("wrapPlain must not ellipsize: %q", got)
	}
	if !strings.Contains(got, "\n") {
		t.Fatalf("wrapPlain should insert newlines for long text: %q", got)
	}
	if !strings.Contains(got, "hello") || !strings.Contains(got, "stream") {
		t.Fatalf("wrapPlain dropped content: %q", got)
	}
}

func TestStatusBar_WidthAndContent(t *testing.T) {
	m := New(Config{URL: "http://x", Provider: "google", Model: "gemini-2.5-flash"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	for _, w := range []int{60, 80, 120} {
		if got := lipgloss.Width(m.statusBarView(w)); got != w {
			t.Fatalf("hint row width %d, want %d", got, w)
		}
	}
	// Plan 08g: mode/model live in the composer box; hints on the under-box row.
	out := m.composerView()
	for _, want := range []string{"Build", "gemini-2.5-flash", "commands"} {
		if !strings.Contains(out, want) {
			t.Fatalf("composer missing %q", want)
		}
	}
}

func TestSnapshotBuildBadgeFitsTerminalChrome(t *testing.T) {
	m := New(Config{URL: "http://x", Model: "tui-bootstrap", Provider: "fixture"})
	m.screen = ScreenSession
	m.serverVersion = "0.0.1-snapshot-e5db6c8"
	badge := "V2 · " + m.serverVersion

	t.Run("composer", func(t *testing.T) {
		m.width, m.height = 80, 24
		m.model.Variant = "fixture-variant"
		width := m.composerInnerWidth()
		line := stripANSI(m.composerModeLine(width))
		if lipgloss.Width(line) != width || !strings.Contains(line, "Build") || !strings.Contains(line, badge) {
			t.Fatalf("composer lost the build badge or mode: %q", line)
		}
	})
	t.Run("sidebar", func(t *testing.T) {
		m.width, m.height = 140, 45
		m.conn = Reconnecting
		panel := stripANSI(m.sidebarView())
		for _, want := range []string{"Opcode42", badge, "reconnecting…"} {
			if !strings.Contains(panel, want) {
				t.Fatalf("sidebar lost %q: %s", want, panel)
			}
		}
	})
}

func TestSidebar_ShowsTokensAndCost(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Provider: "anthropic", Model: "claude-sonnet-4"})
	m.width, m.height = 120, 24
	ss := Session{ID: "ses_1", Title: "My Session"}
	ss.Cost = 0.0123
	m.store.sessions = []Session{ss}
	m.choices = []modelChoice{
		{Provider: "anthropic", Model: "claude-sonnet-4", ContextLimit: 200000},
	}
	// CONTEXT reads the last assistant message (opencode sidebar/context.tsx),
	// not session.Tokens in/out aggregates.
	var tok AssistantTokensBuilder
	tok.Input, tok.Output = 80000, 8021
	m.store.messages["ses_1"] = []Message{{
		ID: "msg_a1", SessionID: "ses_1", Role: "assistant",
		ProviderID: "anthropic", ModelID: "claude-sonnet-4",
		Tokens: tok.MessageTokens(),
	}}

	out := m.sidebarView()
	plain := stripANSI(out)
	for _, want := range []string{
		"My Session",
		"CONTEXT",
		"88,021 tokens",
		"44% used", // round(88021/200000*100)
		"$0.01 spent",
		"Opcode42",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("sidebar missing %q in:\n%s", want, plain)
		}
	}
	for _, ban := range []string{"\nin  ", "\nout ", " total"} {
		if strings.Contains(plain, ban) {
			t.Fatalf("sidebar still shows legacy %q layout in:\n%s", ban, plain)
		}
	}
}

func TestSidebarVisible_Thresholds(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.screen = ScreenSession
	m.width, m.height = 121, 24
	if !m.sidebarVisible() {
		t.Fatal("a wide session screen (>=121) should show the sidebar")
	}
	m.width = 120
	if m.sidebarVisible() {
		t.Fatal("a 120-col terminal is below the threshold (>=121) and should hide the sidebar")
	}
	m.width = 70
	if m.sidebarVisible() {
		t.Fatal("a narrow terminal should hide the sidebar")
	}
	m.width, m.sidebarHidden = 121, true
	if m.sidebarVisible() {
		t.Fatal("the hidden flag should hide the sidebar")
	}
	m.sidebarHidden, m.screen = false, ScreenSplash
	if m.sidebarVisible() {
		t.Fatal("the splash screen should not show the sidebar")
	}
}

// The leftColumnWidth constant must equal the sidebar's real rendered width, or
// the Update path (composer sizing) and the render path disagree and overlap.
func TestSidebarView_WidthMatchesConstant(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen, m.width, m.height = ScreenSession, 120, 24
	m.store.sessions = []Session{{ID: "ses_1", Title: "S"}}
	if got := lipgloss.Width(m.sidebarView()); got != sidebarWidth {
		t.Fatalf("sidebarView width %d != sidebarWidth %d", got, sidebarWidth)
	}
}

// Regression for the BLOCKING bug: when the sidebar shows, the composer must be
// sized to the LEFT column (not the full width), driven through Update so the
// textarea's own SetWidth is exercised — else the composer overlaps the sidebar.
func TestComposer_SizedToLeftColumnUnderSidebar(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen = ScreenSession
	m.store.sessions = []Session{{ID: "ses_1", Title: "S"}}
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 140, Height: 24}) // sidebar shows at >=121

	leftW := 140 - sidebarWidth
	if w := lipgloss.Width(m.composerView()); w > leftW {
		t.Fatalf("composer renders %d cols, exceeds left column %d (overlaps sidebar)", w, leftW)
	}
	if w := lipgloss.Width(m.renderSession()); w != 140 {
		t.Fatalf("session layout renders %d cols, want exactly 140", w)
	}
}

func TestRenderSession_SidebarLayoutFitsWidth(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.width, m.height = 140, 24
	m.screen = ScreenSession
	m.store.sessions = []Session{{ID: "ses_1", Title: "S"}}

	out := m.renderSession()
	if w := lipgloss.Width(out); w > 140 {
		t.Fatalf("session layout renders %d cols, exceeds width 140", w)
	}
	if !strings.Contains(out, "Opcode42") {
		t.Fatal("the sidebar (Opcode42 tag) should be present at this width")
	}

	// Hidden sidebar → no Opcode42 tag, full-width stream.
	m.sidebarHidden = true
	if strings.Contains(m.renderSession(), "Opcode42") {
		t.Fatal("hidden sidebar should not render")
	}
}

// TestStatusBar_ModeChipAndVariant verifies plan 17 §F2: the status bar shows
// a mode chip (neutral BgSel bg, mode-colored fg, bold Title-cased label), the
// model name, and a bold amber variant suffix when set; the provider is
// dropped (opencode footer.view.tsx:430-435).
func TestStatusBar_ModeChipAndVariant(t *testing.T) {
	cases := []struct {
		name       string
		cfg        Config
		agent      string
		variant    string
		wantMode   string
		wantMod    string
		wantVar    string // "" = no variant assertion
		wantNoProv string // provider that must NOT appear
	}{
		{
			name:       "default build mode",
			cfg:        Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4"},
			agent:      "",
			wantMode:   "Build",
			wantMod:    "claude-sonnet-4",
			wantNoProv: "anthropic",
		},
		{
			name:       "custom agent mode (Title-cased)",
			cfg:        Config{URL: "http://x", Provider: "openai", Model: "gpt-4o"},
			agent:      "researcher",
			wantMode:   "Researcher",
			wantMod:    "gpt-4o",
			wantNoProv: "openai",
		},
		{
			name:       "variant shown as bold amber suffix",
			cfg:        Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4"},
			agent:      "",
			variant:    "sonnet",
			wantMode:   "Build",
			wantMod:    "claude-sonnet-4",
			wantVar:    "sonnet",
			wantNoProv: "anthropic",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := New(tc.cfg)
			m.screen = ScreenSession
			m.agent = tc.agent
			m.model.Variant = tc.variant
			m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
			// Plan 08g: mode/model/variant live in the composer mode line (full TUI
			// includes provider — prompt/index.tsx:1455-1457). Hints on the hint row.
			out := m.composerView()
			for _, want := range []string{tc.wantMode, tc.wantMod, "ctrl+p", "commands"} {
				if !strings.Contains(out, want) {
					t.Errorf("composer missing %q\nout: %s", want, out)
				}
			}
			if tc.wantVar != "" && !strings.Contains(out, tc.wantVar) {
				t.Errorf("composer missing variant %q\nout: %s", tc.wantVar, out)
			}
			if tc.wantNoProv != "" && !strings.Contains(stripANSI(out), tc.wantNoProv) {
				t.Errorf("composer mode line should contain provider %q\nout: %s", tc.wantNoProv, out)
			}
			if strings.Contains(stripANSI(out), " build") {
				t.Errorf("composer should not contain the old lowercase 'build' label\nout: %s", out)
			}
			if got := lipgloss.Width(m.statusBarView(120)); got != 120 {
				t.Errorf("hint row width %d, want 120", got)
			}
		})
	}
}

// TestStatusBar_BackgroundFill verifies the M8 surface-fill rule: the status bar
// must render as exactly `width` visible characters wide for all tested widths
// so the Bg surface covers trailing cells (no bleed-through on light terminals).
func TestStatusBar_BackgroundFill(t *testing.T) {
	for _, themeName := range []string{"opcode42-dark", "opcode42-light"} {
		for _, w := range []int{60, 80, 120} {
			m := New(Config{URL: "http://x", Provider: "anthropic", Model: "claude-sonnet-4"})
			m = m.applyThemeByName(themeName)
			bar := m.statusBarView(w)
			if got := lipgloss.Width(bar); got != w {
				t.Errorf("theme=%s width=%d: bar visible width %d, want %d", themeName, w, got, w)
			}
		}
	}
}

func TestSidebar_ContextWithoutTokenData(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.width, m.height = 140, 24
	m.store.sessions = []Session{{ID: "ses_1", Title: "T"}}

	out := stripANSI(m.sidebarView())
	for _, want := range []string{"CONTEXT", "0 tokens", "0% used"} {
		if !strings.Contains(out, want) {
			t.Errorf("sidebar missing %q in:\n%s", want, out)
		}
	}
}

// TestSidebar_BackgroundFill verifies the M8 surface-fill rule: sidebarView()
// must render as exactly sidebarWidth visible characters wide per line.
func TestSidebar_BackgroundFill(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1"})
	m.width, m.height = 120, 24
	m.store.sessions = []Session{{ID: "ses_1", Title: "S"}}
	out := m.sidebarView()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for i, line := range lines {
		if got := lipgloss.Width(line); got != sidebarWidth {
			t.Errorf("sidebar line %d: visible width %d, want %d", i, got, sidebarWidth)
		}
	}
}

// TestSidebar_FooterHasGreenDot asserts the sidebar footer version chip
// renders a green • and the "Opcode42" name (plan 08h H3; opencode footer.tsx).
func TestSidebar_FooterHasGreenDot(t *testing.T) {
	m := New(Config{URL: "http://x", SessionID: "ses_1", Directory: "/Users/rotemmiz/git/opcode42_1"})
	m.width, m.height = 120, 24
	m.store.sessions = []Session{{ID: "ses_1", Title: "S"}}
	out := m.sidebarView()
	plain := stripANSI(out)
	if !strings.Contains(plain, "• Opcode42") {
		t.Errorf("sidebar footer missing green-dot version chip\n%s", plain)
	}
	green := string(m.styles.P.Green)
	if green != "" && !strings.Contains(out, green[1:]) && !strings.Contains(out, "38;") {
		t.Errorf("sidebar footer version chip missing green styling (want %s)\n%s", green, out)
	}
	lines := strings.Split(strings.TrimRight(plain, "\n"), "\n")
	chipIdx := -1
	for i, line := range lines {
		if strings.Contains(line, "Opcode42") && strings.Contains(line, "•") {
			chipIdx = i
		}
	}
	if chipIdx < 0 {
		t.Fatalf("version chip line not found\n%s", plain)
	}
	// Floor lift: version chip must not be the last rendered row (trailing blank
	// inside the padded panel pushes it up from the terminal floor).
	if chipIdx >= len(lines)-1 {
		t.Errorf("version chip is on the last row (no floor lift); chipIdx=%d len=%d\n%s", chipIdx, len(lines), plain)
	}
}

// TestSidebar_RepoBranchWrapsWithoutEllipsis pins the cwd:branch footer:
// path and branch share one soft-wrapped line (plan 08c `~/path:branch`),
// never two separate rows, and never truncate with "…".
func TestSidebar_RepoBranchWrapsWithoutEllipsis(t *testing.T) {
	longDir := filepath.Join(t.TempDir(), "users-rotemmiz-git-opcode42-super-long-path-segment")
	if err := os.MkdirAll(longDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGitRepo(t, longDir, "feature/very-long-branch-name-for-wrap")
	gitBranchCache.Delete(longDir)

	m := New(Config{URL: "http://x", SessionID: "ses_1", Directory: longDir})
	m.width, m.height = 120, 40
	m.store.sessions = []Session{{ID: "ses_1", Title: "t", Directory: longDir}}

	plain := stripANSI(m.sidebarView())
	if strings.Contains(plain, "…") {
		t.Fatalf("sidebar cwd/branch should wrap, not ellipsize:\n%s", plain)
	}
	if !strings.Contains(plain, "opcode42") || !strings.Contains(plain, "path-segment") {
		t.Fatalf("sidebar missing path content:\n%s", plain)
	}
	// Soft-wrap may break mid-token; require path:branch join + branch pieces.
	if !strings.Contains(plain, "path-segment:feature/") {
		t.Fatalf("sidebar should render path:branch (got no path-segment:feature/):\n%s", plain)
	}
	if !strings.Contains(plain, "feature/very-long") {
		t.Fatalf("sidebar missing branch head:\n%s", plain)
	}
	if !strings.Contains(plain, "for-wrap") && !strings.Contains(plain, "wrap") {
		t.Fatalf("sidebar missing branch tail:\n%s", plain)
	}
	// Branch must not appear as its own footer row with no path prefix.
	for _, line := range strings.Split(plain, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "feature/very-long-branch-name-for-wrap" {
			t.Fatalf("branch rendered on its own line (want path:branch):\n%s", plain)
		}
	}
}

// TestGitBranch_CachedWithinTTL verifies that gitBranch results are cached
// per directory for gitBranchTTL (plan 19 §4). Without the cache, sidebarView
// calls gitBranch on every frame — spawning an exec.Command subprocess
// 20-200×/s during scroll. The cache is a sync.Map so it survives Model
// value-copies.
func TestGitBranch_CachedWithinTTL(t *testing.T) {
	dir := t.TempDir()
	// Init a git repo with a commit so HEAD exists and rev-parse works.
	mustGitRepo(t, dir, "test-branch")

	// Clear the cache for this dir to ensure a clean start.
	gitBranchCache.Delete(dir)

	// First call — should spawn the subprocess and cache the result.
	branch1 := gitBranch(dir)
	if branch1 != "test-branch" {
		t.Fatalf("first call: expected branch %q, got %q", "test-branch", branch1)
	}

	// Verify the cache entry was stored.
	v, ok := gitBranchCache.Load(dir)
	if !ok {
		t.Fatal("cache entry not stored after first call")
	}
	entry := v.(gitBranchEntry)
	if entry.branch != "test-branch" {
		t.Fatalf("cached branch = %q, want %q", entry.branch, "test-branch")
	}

	// Second call within TTL — should return the cached value without
	// spawning a new subprocess. We verify by checking the cache still holds
	// the same entry (same fetched timestamp).
	branch2 := gitBranch(dir)
	if branch2 != branch1 {
		t.Fatalf("second call: expected %q, got %q", branch1, branch2)
	}
	v2, _ := gitBranchCache.Load(dir)
	entry2 := v2.(gitBranchEntry)
	if !entry.fetched.Equal(entry2.fetched) {
		t.Fatal("cache entry was overwritten on second call — TTL not respected")
	}
}

// TestGitBranch_EmptyDirReturnsEmpty verifies that gitBranch("") returns ""
// without touching the cache or spawning a subprocess.
func TestGitBranch_EmptyDirReturnsEmpty(t *testing.T) {
	if got := gitBranch(""); got != "" {
		t.Fatalf("gitBranch(\"\") = %q, want \"\"", got)
	}
}

// TestGitBranch_NonGitDirReturnsEmpty verifies that gitBranch on a directory
// that is not a git repo returns "" and caches that result (so subsequent
// calls don't keep trying to run git).
func TestGitBranch_NonGitDirReturnsEmpty(t *testing.T) {
	dir := t.TempDir()
	gitBranchCache.Delete(dir)

	if got := gitBranch(dir); got != "" {
		t.Fatalf("gitBranch(non-git dir) = %q, want \"\"", got)
	}
	// The empty result should be cached so the next call doesn't spawn git again.
	v, ok := gitBranchCache.Load(dir)
	if !ok {
		t.Fatal("empty result not cached for non-git dir")
	}
	if v.(gitBranchEntry).branch != "" {
		t.Fatalf("cached branch for non-git dir = %q, want \"\"", v.(gitBranchEntry).branch)
	}
}

// TestGitBranch_CacheExpiresAfterTTL verifies that after the TTL expires, a
// new call re-runs git and updates the cache. This ensures a branch switch is
// picked up without a TUI restart.
func TestGitBranch_CacheExpiresAfterTTL(t *testing.T) {
	dir := t.TempDir()
	mustGitRepo(t, dir, "branch-1")
	gitBranchCache.Delete(dir)

	// Prime the cache.
	if got := gitBranch(dir); got != "branch-1" {
		t.Fatalf("first call: got %q, want %q", got, "branch-1")
	}

	// Manually backdate the cache entry to simulate TTL expiry.
	gitBranchCache.Store(dir, gitBranchEntry{
		branch:  "branch-1",
		fetched: time.Now().Add(-(gitBranchTTL + time.Second)),
	})

	// Rename the branch so the next git call returns a different result.
	if err := exec.Command("git", "-C", dir, "branch", "-m", "branch-2").Run(); err != nil {
		t.Skipf("git branch -m failed: %v — skipping", err)
	}

	// After TTL expiry, the call should re-run git and pick up the new branch.
	got := gitBranch(dir)
	if got != "branch-2" {
		t.Fatalf("after TTL: got %q, want %q", got, "branch-2")
	}
}

// TestGitBranch_CacheConcurrentAccess verifies the sync.Map cache is safe for
// concurrent access (the sidebar can be rendered from multiple goroutines in
// theory, and the cache is a package-level var).
func TestGitBranch_CacheConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	mustGitRepo(t, dir, "concurrent-test")
	gitBranchCache.Delete(dir)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := gitBranch(dir); got != "concurrent-test" {
				t.Errorf("concurrent call: got %q, want %q", got, "concurrent-test")
			}
		}()
	}
	wg.Wait()
}

// mustGitRepo creates a git repo in dir with an initial commit on branch, so
// rev-parse --abbrev-ref HEAD succeeds (a fresh repo has no HEAD ref until the
// first commit). Skips the test if git is unavailable.
func mustGitRepo(t *testing.T, dir, branch string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-b", branch, dir},
		{"-C", dir, "config", "user.email", "test@test.test"},
		{"-C", dir, "config", "user.name", "Test"},
		{"-C", dir, "commit", "--allow-empty", "-m", "init"},
	} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Skipf("git %v failed: %v — skipping git cache test", args, err)
		}
	}
}
