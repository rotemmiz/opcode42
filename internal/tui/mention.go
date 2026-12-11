package tui

import "strings"

// mentionQuery returns the active "@token" at the end of text: the token must
// start at the beginning or just after whitespace, and run to the end with no
// inner whitespace (a space ends the mention). The bool is false when there's no
// active mention.
func mentionQuery(text string) (string, bool) {
	i := strings.LastIndex(text, "@")
	if i < 0 {
		return "", false
	}
	if i > 0 { // must be token-initial
		switch text[i-1] {
		case ' ', '\t', '\n':
		default:
			return "", false
		}
	}
	tok := text[i+1:]
	if strings.ContainsAny(tok, " \t\n") {
		return "", false // the mention is finished
	}
	return tok, true
}

// acceptMention inserts the selected file and records its reference in the draft.
func (m Model) acceptMention() Model {
	v := m.input.Value()
	if _, ok := mentionQuery(v); !ok || m.ac.sel >= len(m.ac.files) {
		m.ac = autocomplete{}
		return m
	}
	return m.acceptNativeMention(v, m.ac.files[m.ac.sel], strings.LastIndex(v, "@"))
}
