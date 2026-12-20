package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tailscale/hujson"
)

// nativeCLIConfig is the subset of OpenCode's client-local cli.json consumed
// by the native TUI. Nil pointers and empty enums leave the UI defaults intact.
type nativeCLIConfig struct {
	Theme struct {
		Name string `json:"name"`
		Mode string `json:"mode"`
	} `json:"theme"`
	Animations *bool `json:"animations"`
	Mouse      *bool `json:"mouse"`
	Scroll     struct {
		Speed        *float64 `json:"speed"`
		Acceleration *bool    `json:"acceleration"`
	} `json:"scroll"`
	Prompt struct {
		Paste string `json:"paste"`
	} `json:"prompt"`
	Session struct {
		Sidebar      string `json:"sidebar"`
		Thinking     string `json:"thinking"`
		SubmitScroll string `json:"submit_scroll"`
	} `json:"session"`
	Terminal struct {
		Title *bool `json:"title"`
	} `json:"terminal"`
	Diffs struct {
		View string `json:"view"`
	} `json:"diffs"`
}

func nativeCLIConfigDir() string {
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" {
		if home, err := os.UserHomeDir(); err == nil {
			configHome = filepath.Join(home, ".config")
		}
	}
	if configHome == "" {
		return ""
	}
	return filepath.Join(configHome, "opencode")
}

func loadNativeCLIConfig() (nativeCLIConfig, error) {
	return loadNativeCLIConfigFrom(nativeCLIConfigDir(), os.Getenv("OPENCODE_CLI_CONFIG_CONTENT"))
}

// loadNativeCLIConfigFrom reads the global file and applies the inline overlay.
// A missing cli.json permits a read-only fallback to the global V1 tui.json.
func loadNativeCLIConfigFrom(configDir, inline string) (nativeCLIConfig, error) {
	file, fileErr := readNativeCLIConfig(configDir)
	var inlineErr error
	if strings.TrimSpace(inline) != "" {
		var overlay map[string]json.RawMessage
		overlay, inlineErr = parseNativeCLIConfigObject([]byte(inline))
		if inlineErr != nil {
			inlineErr = fmt.Errorf("OPENCODE_CLI_CONFIG_CONTENT: %w", inlineErr)
		} else {
			file = mergeNativeCLIConfigObjects(file, overlay)
		}
	}
	var cfg nativeCLIConfig
	theme := nativeCLIValue[map[string]json.RawMessage](file["theme"])
	cfg.Theme.Name = nativeCLIValue[string](theme["name"])
	cfg.Theme.Mode = cliSettingValue(nativeCLIValue[string](theme["mode"]), "system", "dark", "light")
	cfg.Animations = nativeCLIValue[*bool](file["animations"])
	cfg.Mouse = nativeCLIValue[*bool](file["mouse"])
	scroll := nativeCLIValue[map[string]json.RawMessage](file["scroll"])
	cfg.Scroll.Speed = nativeCLIValue[*float64](scroll["speed"])
	cfg.Scroll.Acceleration = nativeCLIValue[*bool](scroll["acceleration"])
	if cfg.Scroll.Speed != nil && *cfg.Scroll.Speed < 0.001 {
		cfg.Scroll.Speed = nil
	}
	prompt := nativeCLIValue[map[string]json.RawMessage](file["prompt"])
	cfg.Prompt.Paste = cliSettingValue(nativeCLIValue[string](prompt["paste"]), "compact", "full")
	session := nativeCLIValue[map[string]json.RawMessage](file["session"])
	cfg.Session.Sidebar = cliSettingValue(nativeCLIValue[string](session["sidebar"]), "auto", "hide")
	cfg.Session.Thinking = cliSettingValue(nativeCLIValue[string](session["thinking"]), "show", "hide")
	cfg.Session.SubmitScroll = cliSettingValue(nativeCLIValue[string](session["submit_scroll"]), "bottom", "keep")
	terminal := nativeCLIValue[map[string]json.RawMessage](file["terminal"])
	cfg.Terminal.Title = nativeCLIValue[*bool](terminal["title"])
	diffs := nativeCLIValue[map[string]json.RawMessage](file["diffs"])
	cfg.Diffs.View = cliSettingValue(nativeCLIValue[string](diffs["view"]), "auto", "split", "unified")
	return cfg, errors.Join(fileErr, inlineErr)
}

// Invalid individual settings leave the associated default intact.
func nativeCLIValue[T any](data json.RawMessage) T {
	var value T
	if len(data) > 0 && json.Unmarshal(data, &value) == nil {
		return value
	}
	var unset T
	return unset
}

func cliSettingValue(value string, choices ...string) string {
	if slices.Contains(choices, value) {
		return value
	}
	return ""
}

func readNativeCLIConfig(configDir string) (map[string]json.RawMessage, error) {
	if configDir == "" {
		return nil, nil
	}
	path := filepath.Join(configDir, "cli.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return readLegacyCLIConfig(filepath.Join(configDir, "tui.json"))
	}
	if err != nil {
		return nil, err
	}
	cfg, err := parseNativeCLIConfigObject(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func parseNativeCLIConfigObject(data []byte) (map[string]json.RawMessage, error) {
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("expected a JSON object")
	}
	return cfg, nil
}

func mergeNativeCLIConfigObjects(base, overlay map[string]json.RawMessage) map[string]json.RawMessage {
	if base == nil {
		return overlay
	}
	for key, value := range overlay {
		prior := base[key]
		if len(prior) > 0 && prior[0] == '{' && value[0] == '{' {
			left, leftErr := parseNativeCLIConfigObject(prior)
			right, rightErr := parseNativeCLIConfigObject(value)
			if leftErr == nil && rightErr == nil {
				merged, err := json.Marshal(mergeNativeCLIConfigObjects(left, right))
				if err == nil {
					value = merged
				}
			}
		}
		base[key] = value
	}
	return base
}

func readLegacyCLIConfig(path string) (map[string]json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data, err = hujson.Standardize(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	legacy, err := parseNativeCLIConfigObject(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var cfg nativeCLIConfig
	cfg.Theme.Name = nativeCLIValue[string](legacy["theme"])
	cfg.Mouse = nativeCLIValue[*bool](legacy["mouse"])
	cfg.Scroll.Speed = nativeCLIValue[*float64](legacy["scroll_speed"])
	acceleration := nativeCLIValue[map[string]json.RawMessage](legacy["scroll_acceleration"])
	cfg.Scroll.Acceleration = nativeCLIValue[*bool](acceleration["enabled"])
	switch nativeCLIValue[string](legacy["diff_style"]) {
	case "auto":
		cfg.Diffs.View = "auto"
	case "stacked":
		cfg.Diffs.View = "unified"
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return parseNativeCLIConfigObject(encoded)
}
