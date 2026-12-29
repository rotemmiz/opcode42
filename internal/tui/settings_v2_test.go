package tui

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNativeSettingsApplyAtWindowAndComposerEntryPoints(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENCODE_CLI_CONFIG_CONTENT", `{"theme":{"mode":"light"},"animations":false,"mouse":false,"scroll":{"speed":7},`+
		`"prompt":{"paste":"full"},"session":{"sidebar":"hide","thinking":"show","submit_scroll":"keep"},"terminal":{"title":false},"diffs":{"view":"unified"}}`)
	t.Setenv("OPENCODE_DISABLE_MOUSE", "")
	t.Setenv("OPENCODE_DISABLE_TERMINAL_TITLE", "")
	t.Setenv("OPENCODE_FAST_BOOT", "")
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "tui.json"), []byte(`{"scroll_speed":50}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_config", Directory: cwd})
	if m.themeName != "opcode42-light" || !m.noAnim || !m.mouseDisabled || m.scrollLines() != 7 {
		t.Fatalf("wrong appearance or input settings: theme=%s noAnim=%v mouseDisabled=%v scroll=%d",
			m.themeName, m.noAnim, m.mouseDisabled, m.scrollLines())
	}
	if m.pasteSummaryEnabled || !m.sidebarHidden || m.view.hideThinking || m.terminalTitleEnabled {
		t.Fatal("native prompt, sidebar, thinking or terminal settings were not applied")
	}
	m, _ = m.openDiff()
	if !m.diff.unified {
		t.Fatal("opening a diff did not use the configured unified view")
	}
}
