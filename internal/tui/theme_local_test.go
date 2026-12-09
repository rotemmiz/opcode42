package tui

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNativeLocalThemeConfigFlagAndPicker(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("OPENCODE_CLI_CONFIG_CONTENT", "")
	configDir := filepath.Join(xdg, "opencode")
	themesDir := filepath.Join(configDir, "themes")
	if err := os.MkdirAll(themesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeNativeCLIConfigTestFile(t, configDir, "cli.json", `{"theme":{"name":"ocean","mode":"light"}}`)
	writeNativeCLIConfigTestFile(t, themesDir, "ocean.json",
		`{"theme":{"background":{"dark":"#102030","light":"#e4e5e6"}}}`)
	writeNativeCLIConfigTestFile(t, themesDir, "harbor.json",
		`{"theme":{"background":{"dark":"#122436","light":"#c4d5e6"}}}`)

	workspace := t.TempDir()
	workspaceThemes := filepath.Join(workspace, ".opencode", "themes")
	if err := os.MkdirAll(workspaceThemes, 0o700); err != nil {
		t.Fatal(err)
	}
	writeNativeCLIConfigTestFile(t, workspaceThemes, "remote.json", `{"theme":{"background":"#ff0000"}}`)

	configured := NewV2(Config{Directory: workspace})
	if configured.themeName != "ocean" || configured.styles.P.Bg != "#e4e5e6" {
		t.Fatalf("cli.json theme: %s %s", configured.themeName, configured.styles.P.Bg)
	}
	_, ok := configured.themePalette("remote", true)
	if ok {
		t.Fatal("server workspace supplied a theme")
	}
	m := NewV2(Config{Directory: workspace, Theme: "harbor"}).Restore()
	if m.themeName != "harbor" || m.styles.P.Bg != "#c4d5e6" {
		t.Fatalf("--theme should take precedence with configured mode: %s %s", m.themeName, m.styles.P.Bg)
	}

	m = m.openModal(modalThemes, m.themeSelIndex())
	title, rows, _ := m.modalItems()
	if title != "Themes" || rows[m.modalSel] != "● harbor" {
		t.Fatalf("active local theme missing from picker: %q %q", title, rows)
	}
	for i, row := range rows {
		if row == "  ocean" {
			m.modalSel = i
			break
		}
	}
	selected, _ := m.modalSelect()
	m = selected.(Model)
	if m.themeName != "ocean" || m.styles.P.Bg != "#e4e5e6" {
		t.Fatalf("picker did not use the configured light mode: %s %s", m.themeName, m.styles.P.Bg)
	}

	m.mdCache[mdCacheKey{}] = mdCacheEntry{}
	m.mdBlockCache[mdBlockCacheKey{}] = "stale"
	m.diffCache[diffCacheKey{}] = "stale"
	m.cfg.Theme = ""
	m.clientCLI.Theme.Name = "missing-theme"
	m.clientCLI.Theme.Mode = "dark"
	m = m.applyNativeCLIConfig()
	if m.themeName != "ocean" || m.styles.P.Bg != "#102030" || len(m.mdCache)+len(m.mdBlockCache)+len(m.diffCache) != 0 {
		t.Fatal("same-name theme mode switch retained the previous palette or render cache")
	}
}

func TestNativeLocalThemeFromHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("OPENCODE_CLI_CONFIG_CONTENT", `{"theme":{"name":"broken","mode":"light"}}`)
	dir := filepath.Join(home, ".config", "opencode", "themes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeNativeCLIConfigTestFile(t, dir, "dawn.json", `{"theme":{"text":{"dark":"#123456","light":"#456789"}}}`)
	writeNativeCLIConfigTestFile(t, dir, "broken.json", `{"theme":`)
	m := NewV2(Config{})
	if _, ok := m.themePalette("broken", false); ok || m.themeName != "opcode42-light" {
		t.Fatalf("invalid theme prevented the built-in light fallback: %s", m.themeName)
	}
	palette, ok := m.themePalette("dawn", false)
	if !ok || palette.Fg != "#456789" {
		t.Fatalf("home fallback theme missing: %v %v", palette.Fg, ok)
	}
}
