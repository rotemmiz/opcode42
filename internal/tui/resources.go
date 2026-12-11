package tui

// mcpItem is the sidebar and modal entry for a configured MCP server.
type mcpItem struct {
	Name   string
	Status string
}

type skillItem struct {
	Name        string
	Description string
}

type (
	mcpLoadedMsg struct {
		items []mcpItem
		err   error
	}
	skillsLoadedMsg struct {
		items []skillItem
		err   error
	}
)

// helpRows is the static keybinding/command reference for the help overlay
// (plan 08a §E, expanded in plan 08e §F3 to cover the full keybind surface).
//
// The rows are grouped by category (Navigation, Sessions & models, Display,
// Tools & output, Terminal & drafts, Subagents, Global) so the ~40 keybinds
// the TUI now has are scannable. The width is bounded by the modal panel
// (truncate(row, 52) in modalItems); the two-column "chord  description"
// format keeps each row within that bound. The chord keys match
// handleLeaderKey (model.go) and whichKeyChords (whichkey.go) — the
// TestHelpModal_ContainsAllKeybinds test pins the major ones.
func helpRows() []string {
	return []string{
		"Navigation",
		"  ↑/↓          scroll stream / recall history",
		"  pgup/pgdn    scroll stream by a page",
		"  g / G        first / last message",
		"  enter        send prompt",
		"  !            shell mode (run, output → context)",
		"  esc          exit shell mode / close overlay",
		"",
		"Sessions & models",
		"  ctrl+p       command palette",
		"  ctrl+t       cycle model variant",
		"  ctrl+x l     sessions list",
		"  ctrl+x n     new session",
		"  ctrl+x m     switch model",
		"  ctrl+x a     switch agent",
		"  ctrl+x p     palette (alt)",
		"",
		"Display",
		"  ctrl+x b     toggle sidebar",
		"  ctrl+x t     toggle tasks dock",
		"  ctrl+x g     timeline (revert to a turn)",
		"  ctrl+x s     status modal",
		"  ctrl+x c     compact / summarize context",
		"  ctrl+x k     connect to daemon (mDNS)",
		"  ctrl+x u     undo last turn (revert)",
		"  ctrl+x U     redo (unrevert)",
		"  ctrl+x L     jump toward last user turn",
		"  ctrl+r       rename session",
		"  ctrl+d       delete session (press twice)",
		"",
		"Copy & selection",
		"  ctrl+x y     copy last response",
		"  ctrl+v       paste clipboard (images: not ⌘V)",
		"  Shift+drag   select text (mouse capture on)",
		"  ctrl+p       → Enable terminal text selection",
		"",
		"Thinking & tools",
		"  ctrl+x r     thinking hide/show (default hide)",
		"  ctrl+x f     fold/unfold reasoning body",
		"  ctrl+x o     hide/show tool output",
		"  ctrl+x v     fold/unfold last tool",
		"",
		"Terminal & drafts",
		"  ctrl+x `     embedded terminal (ctrl+] exit)",
		"  ctrl+x e     edit composer in $EDITOR",
		"  ctrl+x d     review session changes (diff)",
		"  ctrl+x w     stash composer draft",
		"",
		"Subagents",
		"  ctrl+x ↓     descend into first child",
		"  ↑            return to parent (in child)",
		"  ← / →        prev / next sibling (in child)",
		"  ctrl+b       background sync subagents",
		"",
		"Help & global",
		"  F1           this help overlay",
		"  ctrl+x h     this help overlay (alt)",
		"  /help        this help overlay (slash)",
		"  ctrl+c       quit",
		"",
		"Slash commands",
		"  /new /sessions /models /agents /themes",
		"  /timeline /diff /terminal /variant /stash",
		"  /status /connect /help /share /unshare",
		"  /compact /export /copy /docs",
	}
}
