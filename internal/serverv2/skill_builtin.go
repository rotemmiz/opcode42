package serverv2

import (
	_ "embed"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
)

//go:embed skills/opencode.md
var opencodeSkill string

//go:embed skills/report.md
var reportSkill string

//go:embed skills/browser.md
var browserSkill string

func builtinSkills(version string, entries []config.Entry) (core, browser []resource.V2Skill) {
	builtin := func(id, name, description, content string) resource.V2Skill {
		return resource.V2Skill{
			ID: id, Name: name, Description: &description, Path: "skill://" + id + "/SKILL.md", Content: content,
		}
	}
	core = []resource.V2Skill{
		builtin("opencode", "OpenCode",
			"Use this skill for any question about OpenCode itself, including how OpenCode works, using or configuring it, "+
				"migrating from V1 to V2, troubleshooting it, developing plugins or integrations, using the OpenCode SDK, "+
				"clients, server, or API, and contributing to the OpenCode codebase. Also use it for OpenCode agents, commands, "+
				"skills, tools, permissions, MCP servers, providers, models, themes, keybinds, formatters, the CLI, TUI, "+
				"desktop app, and web app.",
			opencodeSkill),
		builtin("report", "Report",
			"Use when the user wants to report an opencode issue or bug. Collect standard diagnostics, "+
				"add user-specific reproduction context, and publish the issue with GitHub CLI.",
			reportSkill+reportSkillDiagnostics(version, entries)),
	}
	if !config.ExcludesBuiltinPlugin(entries, "opencode.browser") {
		browser = []resource.V2Skill{
			builtin("browser", "Browser",
				"Use the in-app browser: open and read pages, click and fill forms, take screenshots, "+
					"check console and network logs, and profile performance and memory. Load it before your first browser tool call.",
				browserSkill),
		}
	}
	return core, browser
}

func reportSkillDiagnostics(version string, entries []config.Entry) string {
	var terminal []string
	for _, key := range []string{"TERM_PROGRAM", "TERM", "COLORTERM"} {
		if value := os.Getenv(key); value != "" {
			terminal = append(terminal, key+"="+value)
		}
	}
	if len(terminal) == 0 {
		terminal = append(terminal, "Unavailable: terminal environment variables are not set")
	}
	shell := "Unavailable: shell environment variable is not set"
	for _, key := range []string{"SHELL", "ComSpec", "COMSPEC"} {
		if value := os.Getenv(key); value != "" {
			shell = value
			break
		}
	}
	var packages []string
	for _, entry := range entries {
		plugins, _ := entry.Info["plugins"].([]any)
		for _, plugin := range plugins {
			pkg, _ := plugin.(string)
			if config, ok := plugin.(map[string]any); ok {
				pkg, _ = config["package"].(string)
			}
			if pkg != "" {
				packages = append(packages, pkg)
			}
		}
	}
	slices.Sort(packages)
	if len(packages) == 0 {
		packages = append(packages, "None found in config")
	}
	return strings.Join([]string{
		"", "", "## Runtime Diagnostics Snapshot", "",
		"These values were captured when the built-in report skill was registered. Verify them before publishing.",
		"",
		"- server version: " + version,
		"- Daemon: Opcode42 Go",
		"- OS: " + runtime.GOOS + " " + runtime.GOARCH,
		"- Terminal: " + strings.Join(terminal, ", "),
		"- Shell: " + shell,
		"- Configured plugins: " + strings.Join(packages, ", "),
		"- Daemon logs: stderr",
	}, "\n")
}
