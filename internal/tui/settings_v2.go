package tui

import (
	"math"
	"os"
)

func (m Model) applyNativeCLIConfig() Model {
	cfg := m.clientCLI
	switch cfg.Theme.Mode {
	case "system":
		m.termDark, m.themeModeLocked = m.nativeTerminalDark, false
	case "dark", "light":
		m.termDark, m.themeModeLocked = cfg.Theme.Mode == "dark", true
	}
	name := m.themeName
	if cfg.Theme.Name != "" && m.cfg.Theme == "" {
		if _, ok := m.themePalette(cfg.Theme.Name, m.termDark); ok {
			name = cfg.Theme.Name
		}
	}
	if name != m.themeName || cfg.Theme.Mode != "" {
		m = m.applyThemeForMode(name, m.termDark)
	}
	if cfg.Animations != nil && !m.cfg.NoAnim && !m.fastBoot {
		m.noAnim = !*cfg.Animations
	}
	if cfg.Mouse != nil && os.Getenv("OPENCODE_DISABLE_MOUSE") == "" {
		m.mouseDisabled = !*cfg.Mouse
	}
	if cfg.Scroll.Speed != nil && (cfg.Scroll.Acceleration == nil || !*cfg.Scroll.Acceleration) {
		m.scrollStep = int(max(1, min(math.Round(*cfg.Scroll.Speed), math.MaxInt32)))
	}
	if cfg.Prompt.Paste != "" {
		m.pasteSummaryEnabled = cfg.Prompt.Paste == "compact"
	}
	if cfg.Session.Sidebar != "" {
		m.sidebarHidden = cfg.Session.Sidebar == "hide"
	}
	if cfg.Session.Thinking != "" {
		m.view.hideThinking = cfg.Session.Thinking == "hide"
	}
	if cfg.Terminal.Title != nil && os.Getenv("OPENCODE_DISABLE_TERMINAL_TITLE") == "" {
		m.terminalTitleEnabled = *cfg.Terminal.Title
	}
	return m
}
