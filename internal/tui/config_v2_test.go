package tui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeCLIConfigLoadsXDGAndDeepOverlays(t *testing.T) {
	xdg := t.TempDir()
	dir := filepath.Join(xdg, "opencode")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("OPENCODE_CLI_CONFIG_CONTENT", `{
		"theme": {"mode": "dark"},
		"mouse": false,
		"scroll": {"acceleration": false},
		"session": {"submit_scroll": "keep"},
		"terminal": {"title": null},
		"future": ["override"]
	}`)
	writeNativeCLIConfigTestFile(t, dir, "cli.json", `{
		"theme": {"name": "tokyonight", "mode": "light"},
		"animations": false,
		"mouse": true,
		"scroll": {"speed": 2.5, "acceleration": true},
		"prompt": {"paste": "full"},
		"session": {"sidebar": "hide", "thinking": "show", "submit_scroll": "bottom"},
		"terminal": {"title": false},
		"diffs": {"view": "split"},
		"keybinds": {"app.exit": ["ctrl+c", "ctrl+d"]},
		"future": 1e999
	}`)
	cfg, err := loadNativeCLIConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Theme.Name != "tokyonight" || cfg.Theme.Mode != "dark" || cfg.Prompt.Paste != "full" ||
		cfg.Session.Sidebar != "hide" || cfg.Session.Thinking != "show" || cfg.Session.SubmitScroll != "keep" ||
		cfg.Diffs.View != "split" {
		t.Fatalf("unexpected native settings: %+v", cfg)
	}
	if cfg.Animations == nil || *cfg.Animations || cfg.Mouse == nil || *cfg.Mouse || cfg.Terminal.Title != nil {
		t.Fatalf("unexpected false or unset values: %+v", cfg)
	}
	if cfg.Scroll.Speed == nil || *cfg.Scroll.Speed != 2.5 || cfg.Scroll.Acceleration == nil || *cfg.Scroll.Acceleration {
		t.Fatalf("unexpected scroll settings: %+v", cfg.Scroll)
	}
}

func TestNativeCLIConfigLegacyFallbackIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	const legacy = `{
		"theme": "opencode",
		"mouse": false,
		"scroll_speed": 4,
		"scroll_acceleration": {"enabled": false},
		"diff_style": "stacked",
		// The native parser ignores legacy application settings outside its subset.
		"keybinds": {"app_exit": ["ctrl+c"]},
	}`
	legacyPath := writeNativeCLIConfigTestFile(t, dir, "tui.json", legacy)

	cfg, err := loadNativeCLIConfigFrom(dir, `{"theme":{"mode":"system"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Theme.Name != "opencode" || cfg.Theme.Mode != "system" || cfg.Mouse == nil || *cfg.Mouse ||
		cfg.Scroll.Speed == nil || *cfg.Scroll.Speed != 4 || cfg.Diffs.View != "unified" {
		t.Fatalf("unexpected fallback settings: %+v", cfg)
	}
	if _, err := os.Stat(filepath.Join(dir, "cli.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only load created cli.json: %v", err)
	}
	if saved, err := os.ReadFile(legacyPath); err != nil || string(saved) != legacy {
		t.Fatalf("legacy file changed: %q, %v", saved, err)
	}

	writeNativeCLIConfigTestFile(t, dir, "cli.json", `{"terminal":{"title":false}}`)
	cfg, err = loadNativeCLIConfigFrom(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Theme.Name != "" || cfg.Mouse != nil || cfg.Scroll.Speed != nil || cfg.Diffs.View != "" ||
		cfg.Terminal.Title == nil || *cfg.Terminal.Title {
		t.Fatalf("legacy settings leaked into cli.json: %+v", cfg)
	}
}

func TestNativeCLIConfigIgnoresInvalidSettingsAndReportsInvalidSources(t *testing.T) {
	dir := t.TempDir()
	writeNativeCLIConfigTestFile(t, dir, "cli.json", `{
		"theme": {"name": "opencode", "mode": 42},
		"mouse": "off",
		"animations": true,
		"scroll": {"speed": 0},
		"prompt": {"paste": "unsupported"},
		"session": {"thinking": "hide"}
	}`)
	cfg, err := loadNativeCLIConfigFrom(dir, "null")
	if err == nil || !strings.Contains(err.Error(), "OPENCODE_CLI_CONFIG_CONTENT") {
		t.Fatalf("expected an inline source error, got %v", err)
	}
	if cfg.Theme.Name != "opencode" || cfg.Theme.Mode != "" || cfg.Mouse != nil ||
		cfg.Animations == nil || !*cfg.Animations || cfg.Scroll.Speed != nil || cfg.Prompt.Paste != "" ||
		cfg.Session.Thinking != "hide" {
		t.Fatalf("invalid settings affected usable CLI settings: %+v", cfg)
	}

	writeNativeCLIConfigTestFile(t, dir, "tui.json", `{"theme":"legacy"}`)
	writeNativeCLIConfigTestFile(t, dir, "cli.json", "[")
	cfg, err = loadNativeCLIConfigFrom(dir, `{"terminal":{"title":true}}`)
	if err == nil || !strings.Contains(err.Error(), "cli.json") ||
		cfg.Theme.Name != "" || cfg.Terminal.Title == nil || !*cfg.Terminal.Title {
		t.Fatalf("invalid native file fallback: %+v, %v", cfg, err)
	}
}

func writeNativeCLIConfigTestFile(t *testing.T, dir, name, contents string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
