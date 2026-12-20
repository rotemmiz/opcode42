package tui

// modelChoice is one selectable provider/model pair in the model switcher.
type modelChoice struct {
	Provider string   // provider id (e.g. "anthropic")
	Model    string   // model id (e.g. "claude-sonnet-4")
	Variants []string // model-variant ids (e.g. "default", "thinking"); plan 08b §7
	// ContextLimit is the model's context-window size (Model.limit.context).
	// Cached on the choice so the sidebar's context gauge can resolve the
	// denominator synchronously from m.choices. Zero when the daemon didn't
	// report a limit.
	ContextLimit int
}

// label is the row text: "provider / model".
func (c modelChoice) label() string { return c.Provider + " / " + c.Model }

// modelSelIndex is the position of the active model in the choices list (0 when
// not found), so the switcher opens pre-highlighted on the current model.
func (m Model) modelSelIndex() int {
	for i, ch := range m.choices {
		if ch.Provider == m.model.Provider && ch.Model == m.model.Model {
			return i
		}
	}
	return 0
}
