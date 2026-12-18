package theme

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadLocalThemesReservesBuiltinsAndSkipsInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	for name, contents := range map[string]string{
		"alpha.json":        `{"defs":{"ink":{"dark":"#123456","light":"#1234"}},"theme":{"text":"ink","border":"#wrong"}}`,
		"zeta.json":         `{"theme":{"background":"#304050"}}`,
		"opencode.json":     `{"theme":{"text":"#abcdef"}}`,
		"monochrome.json":   `{"theme":{"text":"#abcdef"}}`,
		"broken.json":       `{"theme":`,
		"empty.json":        `{"theme":{}}`,
		"incompatible.json": `{"base":{"text":{"base":"#123456"}}}`,
		"ignored.txt":       `{"theme":{"background":"#304050"}}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "folder.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	themes := LoadLocalThemes(dir)
	if len(themes) != 2 || themes[0].Name != "alpha" || themes[1].Name != "zeta" {
		t.Fatalf("unexpected local themes: %v", themes)
	}
	if dark, light := themes[0].ForMode(true), themes[0].ForMode(false); dark.Fg != "#123456" || light.Fg != "#123" || dark.Border != Default().Border || light.Border != Light().Border {
		t.Fatalf("unexpected variants or invalid-token fallback: dark=%s/%s light=%s/%s",
			dark.Fg, dark.Border, light.Fg, light.Border)
	}
}

func TestLocalV2ThemeProjectsModesAndHueAliases(t *testing.T) {
	const definition = `{
		"base": {
			"background": {"base": "$hue.neutral.900", "raised": {"high": "#334455"}},
			"text": {"base": "$hue.neutral.100", "muted": "$text.base"},
			"syntax": {"keyword": "$hue.accent.400"},
			"markdown": {"emphasis": "$hue.accent.400"},
			"diff": {"text": {"added": "#667788"}}
		},
		"dark": {
			"hue": {
				"ocean": {"100": "#ccddff", "400": "#497ade", "900": "#112233"},
				"neutral": "$hue.ocean", "interactive": "$hue.ocean", "accent": "$hue.interactive"
			}
		},
		"light": {
			"hue": {
				"day": {"100": "#334466", "400": "#8844aa", "900": "#f0f1f2"},
				"neutral": "$hue.day", "interactive": "$hue.day", "accent": "$hue.interactive"
			},
			"background": {"raised": {"high": "#d0d1d2"}},
			"diff": {"text": {"added": "#324678"}}
		}
	}`
	local, ok := parseLocalTheme("ocean", []byte(definition))
	if !ok {
		t.Fatal("V2 theme not loaded")
	}
	dark, light := local.ForMode(true), local.ForMode(false)
	if dark.Bg != "#112233" || light.Bg != "#f0f1f2" || dark.BgElev != "#334455" || light.BgElev != "#d0d1d2" {
		t.Fatalf("unexpected V2 surface aliases or overrides: dark=%s/%s light=%s/%s",
			dark.Bg, dark.BgElev, light.Bg, light.BgElev)
	}
	if dark.FgDim != "#ccddff" || light.FgDim != "#334466" ||
		dark.Syntax.Keyword != "#497ade" || light.Syntax.Keyword != "#8844aa" ||
		dark.Markdown.Emph != "#497ade" || light.Diff.Added != "#324678" {
		t.Fatalf("unexpected V2 mapped colors: dark=%+v light=%+v", dark, light)
	}

	single, ok := parseLocalTheme("dawn", []byte(`{"base":{"text":{"base":"#212528"}},"light":{"border":{"base":"#aaa"}}}`))
	if !ok || single.ForMode(true) != single.ForMode(false) || single.ForMode(true).Fg != "#212528" {
		t.Fatal("single-mode theme should use its only mode in either appearance")
	}
}
