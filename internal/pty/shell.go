package pty

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// loginShells are shells that accept a "-l" login flag, mirroring opencode's
// shell META table (shell/shell.ts:10-19).
var loginShells = map[string]bool{
	"bash": true, "dash": true, "fish": true, "ksh": true, "sh": true, "zsh": true,
}

// candidateShells is the fallback list opencode advertises (shell/shell.ts:104).
var candidateShells = []string{"/bin/bash", "/bin/zsh", "/bin/sh"}

// PreferredShell returns the shell to spawn: the config shell if set, else
// $SHELL, else a platform default (shell/shell.ts:126-129,198).
func PreferredShell(configShell string) string {
	if configShell != "" {
		return configShell
	}
	if s := os.Getenv("SHELL"); s != "" {
		return s
	}
	if isDarwin() {
		return "/bin/zsh"
	}
	return "/bin/sh"
}

// isLoginShell reports whether file is a shell that takes a "-l" login flag
// (shell/shell.ts:137-138).
func isLoginShell(file string) bool {
	return loginShells[filepath.Base(file)]
}

// ListShells returns the available shells opencode would advertise at
// GET /pty/shells (shell/shell.ts:104): the candidates that exist on disk.
func ListShells() []string {
	out := []string{}
	for _, s := range candidateShells {
		if _, err := os.Stat(s); err == nil {
			out = append(out, s)
		}
	}
	return out
}

// ShellOption names a shell and whether agent commands can use it.
type ShellOption struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Acceptable bool   `json:"acceptable"`
}

// NativeShells lists the V2 shell choices independently of the current shell.
func NativeShells() []ShellOption {
	candidates := candidateShells
	if runtime.GOOS == "windows" {
		candidates = windowsShellCandidates()
	} else if content, err := os.ReadFile("/etc/shells"); err == nil && len(content) != 0 {
		candidates = strings.Split(string(content), "\n")
	}
	options := []ShellOption{}
	seen := make(map[string]bool)
	for _, item := range candidates {
		if strings.TrimSpace(item) == "" || strings.HasPrefix(item, "#") || seen[item] {
			continue
		}
		seen[item] = true
		resolved := nativeShellPath(item)
		if resolved == "" {
			continue
		}
		// On Unix the advertised path retains the spelling from /etc/shells.
		if runtime.GOOS == "windows" {
			item = resolved
		}
		name, acceptable := nativeShellName(item), nativeShellCompatible(item)
		if nativeShellPath(name) == "" {
			name = item
		}
		options = append(options, ShellOption{item, name, acceptable})
	}
	return options
}

// ResolveNativeShell chooses the configured or environment shell. Agent tool
// calls enable compatibility filtering, while terminal clients can use any
// installed shell.
func ResolveNativeShell(configured string, compatible bool) string {
	if configured == "" {
		configured = os.Getenv("SHELL")
	}
	if !compatible || nativeShellCompatible(configured) {
		if path := nativeShellPath(configured); path != "" {
			return path
		}
	}
	if runtime.GOOS == "windows" {
		for _, candidate := range windowsShellCandidates() {
			if path := nativeShellPath(candidate); path != "" {
				return path
			}
		}
		return "cmd.exe"
	}
	if runtime.GOOS == "darwin" {
		return "/bin/zsh"
	}
	if path := nativeShellPath("bash"); path != "" {
		return path
	}
	return "/bin/sh"
}

// NativeShellArgs forms the command invocation for the selected V2 shell.
func NativeShellArgs(shell, command string) []string {
	switch nativeShellName(shell) {
	case "cmd":
		return []string{"/c", command}
	case "powershell", "pwsh":
		return []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", command}
	case "zsh":
		return []string{"+o", "nomatch", "-c", command}
	default:
		return []string{"-c", command}
	}
}

func windowsShellCandidates() []string {
	var bash string
	if git, err := exec.LookPath("git"); err == nil {
		bash = filepath.Join(filepath.Dir(filepath.Dir(git)), "bin", "bash.exe")
	}
	system := os.Getenv("COMSPEC")
	if system == "" {
		system = "cmd.exe"
	}
	return []string{"pwsh", "powershell", bash, system}
}

func nativeShellName(file string) string {
	slash := strings.ReplaceAll(file, "\\", "/")
	name := strings.ToLower(filepath.Base(slash))
	return strings.TrimSuffix(name, ".exe")
}

func nativeShellCompatible(file string) bool {
	name := nativeShellName(file)
	return name != "fish" && name != "nu"
}

func nativeShellPath(shell string) string {
	if shell == "" {
		return ""
	}
	if filepath.IsAbs(shell) {
		if info, err := os.Stat(shell); err == nil && info.Mode().IsRegular() {
			return shell
		}
		return ""
	}
	if path, err := exec.LookPath(shell); err == nil {
		return path
	}
	cache := os.Getenv("XDG_CACHE_HOME")
	if cache == "" {
		if home, err := os.UserHomeDir(); err == nil {
			cache = filepath.Join(home, ".cache")
		}
	}
	if cache != "" && filepath.Base(shell) == shell {
		if path, err := exec.LookPath(filepath.Join(cache, "opencode", "bin", shell)); err == nil {
			return path
		}
	}
	return ""
}
