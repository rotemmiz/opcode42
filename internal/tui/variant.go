package tui

// Model variants (plan 08b §7). A model can expose alternate configurations
// (e.g. a reasoning/effort "variant") via Model.variants; the chosen variant id
// rides POST /session/{id}/message as an optional `variant` field. The picker +
// ctrl+t cycle hang off the active model.

// activeVariants returns the variant ids of the currently selected model.
func (m Model) activeVariants() []string {
	for _, ch := range m.choices {
		if ch.Provider == m.model.Provider && ch.Model == m.model.Model {
			return ch.Variants
		}
	}
	return nil
}

// displayVariant is the amber mode-line suffix to the right of the provider
// (opencode prompt/index.tsx showVariant). Shows the selected variant when it
// is set and either present in the model catalog or a non-"default" sticky
// value (catalog may not have loaded yet). "default" only shows when the
// catalog lists it — matching opencode's current()/list() check.
func (m Model) displayVariant() string {
	v := m.model.Variant
	if v == "" {
		return ""
	}
	if vs := m.activeVariants(); len(vs) > 0 {
		if indexOfString(vs, v) < 0 {
			return ""
		}
		return v
	}
	if v == "default" {
		return ""
	}
	return v
}

// indexOfString returns the position of v in ss, or -1.
func indexOfString(ss []string, v string) int {
	for i := range ss {
		if ss[i] == v {
			return i
		}
	}
	return -1
}

// cycleVariant advances to the next variant of the active model (wrapping). The
// variants list already includes "default", so cycling reaches the no-variant
// state without a synthetic entry.
func (m Model) cycleVariant() Model {
	vs := m.activeVariants()
	if len(vs) == 0 {
		m.status = "this model has no variants"
		return m
	}
	next := vs[(indexOfString(vs, m.model.Variant)+1)%len(vs)]
	m.model.Variant = next
	m.status = "variant · " + next
	m.persist()
	return m
}

// variantSelIndex is the active variant's row in the picker (0 when unset).
func (m Model) variantSelIndex() int {
	if i := indexOfString(m.activeVariants(), m.model.Variant); i > 0 {
		return i
	}
	return 0
}

// syncPromptFromLastUser restores agent/model/variant from the open session's
// latest user message (opencode prompt/index.tsx:306-327). Called after
// history ingest so a shared session shows the same mode-line variant as
// opencode instead of a blank slot after the provider.
func (m Model) syncPromptFromLastUser() Model {
	sid := m.cfg.SessionID
	if sid == "" {
		return m
	}
	msgs := m.store.messages[sid]
	var last *Message
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			last = &msgs[i]
			break
		}
	}
	if last == nil {
		return m
	}
	if last.Agent != "" {
		for _, a := range m.cycleableAgents() {
			if a.name == last.Agent {
				m.agent = last.Agent
				break
			}
		}
		// Agents may not be loaded yet — still accept a non-empty agent so
		// the mode chip updates; agentsLoadedMsg will drop unknowns later.
		if len(m.agents) == 0 {
			m.agent = last.Agent
		}
	}
	if last.Model != nil && last.Model.ProviderID != "" && last.Model.ModelID != "" {
		m.model = promptModel{
			Provider: last.Model.ProviderID,
			Model:    last.Model.ModelID,
			Variant:  last.Model.Variant,
		}
	}
	return m
}
