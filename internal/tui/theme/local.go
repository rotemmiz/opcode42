package theme

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// LocalTheme holds both palettes for a file in the client configuration directory.
type LocalTheme struct {
	Name  string
	dark  Palette
	light Palette
}

// ForMode selects the palette for the requested terminal appearance.
func (t LocalTheme) ForMode(dark bool) Palette {
	if dark {
		return t.dark
	}
	return t.light
}

// LoadLocalThemes reads JSON theme files in filename order. Built-in names
// take precedence and unreadable or incompatible files are skipped.
func LoadLocalThemes(directory string) []LocalTheme {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	reserved := make(map[string]bool)
	for _, builtin := range Palettes() {
		reserved[builtin.Name] = true
	}
	var themes []LocalTheme
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || name == "" || reserved[name] || !entry.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			continue
		}
		if local, ok := parseLocalTheme(name, data); ok {
			themes = append(themes, local)
		}
	}
	return themes
}

func parseLocalTheme(name string, data []byte) (LocalTheme, bool) {
	var file struct {
		themeJSON
		Base  map[string]any `json:"base"`
		Dark  map[string]any `json:"dark"`
		Light map[string]any `json:"light"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return LocalTheme{}, false
	}
	if len(file.Theme) != 0 {
		return LocalTheme{
			Name:  name,
			dark:  paletteFromTheme(file.themeJSON, true),
			light: paletteFromTheme(file.themeJSON, false),
		}, true
	}
	if len(file.Base) == 0 || (len(file.Dark) == 0 && len(file.Light) == 0) {
		return LocalTheme{}, false
	}
	if len(file.Dark) == 0 {
		palette, ok := projectLocalTheme(file.Base, file.Light, false)
		return LocalTheme{Name: name, dark: palette, light: palette}, ok
	}
	if len(file.Light) == 0 {
		palette, ok := projectLocalTheme(file.Base, file.Dark, true)
		return LocalTheme{Name: name, dark: palette, light: palette}, ok
	}
	dark, darkOK := projectLocalTheme(file.Base, file.Dark, true)
	light, lightOK := projectLocalTheme(file.Base, file.Light, false)
	return LocalTheme{Name: name, dark: dark, light: light}, darkOK && lightOK
}
