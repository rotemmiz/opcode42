package tui

import (
	"fmt"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeMention struct {
	start, end int
	file       string
	token      string
}

type nativeFilesMsg struct {
	client    *openv2.Client
	directory string
	query     string
	matches   []openv2.FileMatch
}

type nativePeekMsg struct {
	client    *openv2.Client
	directory string
	path      string
	body      []byte
	truncated bool
	err       error
}

func (m Model) requestNativeFiles(query string) tea.Cmd {
	if m.native == nil || m.serverVersion == "" || strings.TrimSpace(query) == "" {
		return nil
	}
	directory := m.promptDirectory()
	return func() tea.Msg {
		matches, _ := m.native.FindFiles(m.ctx, directory, query, maxMentionRows)
		return nativeFilesMsg{client: m.native, directory: directory, query: query, matches: matches}
	}
}

func (m Model) requestNativePeek(name string) tea.Cmd {
	if m.native == nil || m.serverVersion == "" {
		return nil
	}
	directory := m.promptDirectory()
	return func() tea.Msg {
		relative := name
		if path.IsAbs(name) {
			relative = strings.TrimPrefix(name, strings.TrimRight(directory, "/")+"/")
		}
		content, truncated, err := m.native.ReadFile(m.ctx, directory, relative, 32<<10)
		return nativePeekMsg{client: m.native, directory: directory, path: name, body: content, truncated: truncated, err: err}
	}
}

func (m Model) nativePeekResult(msg nativePeekMsg) Model {
	if msg.client != m.native || msg.directory != m.promptDirectory() || msg.path != m.peek.path || !m.peek.open {
		return m
	}
	if msg.err != nil {
		m.peek.kind, m.peek.subtitle, m.peek.text = peekError, msg.err.Error(), ""
		return m.rerenderFull()
	}
	if !utf8.Valid(msg.body) || strings.ContainsRune(string(msg.body), 0) {
		m.peek.kind, m.peek.subtitle = peekMeta, "binary"
		m.peek.text = fmt.Sprintf("%d bytes", len(msg.body))
	} else {
		m.peek.kind, m.peek.subtitle = peekText, "text"
		m.peek.text = excerptText(string(msg.body))
	}
	if msg.truncated {
		m.peek.subtitle += " · preview"
	}
	return m.rerenderFull()
}

func (m Model) acceptNativeMention(previous, selected string, position int) Model {
	token := "@" + selected
	updated := previous[:position] + token + " "
	m.nativeMentions = editNativeMentions(m.nativeMentions, previous, updated)
	if directory := m.promptDirectory(); path.IsAbs(directory) && !path.IsAbs(selected) {
		absolute := path.Join(directory, selected)
		if strings.HasPrefix(absolute, strings.TrimRight(directory, "/")+"/") {
			m.nativeMentions = append(m.nativeMentions, nativeMention{start: position, end: position + len(token),
				file: absolute, token: token})
		}
	}
	m.input.SetValue(updated)
	m.input.CursorEnd()
	m.ac = autocomplete{}
	return m.resizeComposer()
}

func editNativeMentions(mentions []nativeMention, previous, updated string) []nativeMention {
	if previous == updated || len(mentions) == 0 {
		return mentions
	}
	prefix := 0
	for prefix < min(len(previous), len(updated)) && previous[prefix] == updated[prefix] {
		prefix++
	}
	oldEnd, newEnd := len(previous), len(updated)
	for oldEnd > prefix && newEnd > prefix && previous[oldEnd-1] == updated[newEnd-1] {
		oldEnd--
		newEnd--
	}
	var retained []nativeMention
	for _, mention := range mentions {
		switch {
		case mention.end <= prefix:
		case mention.start >= oldEnd:
			mention.start += newEnd - oldEnd
			mention.end += newEnd - oldEnd
		default:
			continue
		}
		if mention.start >= 0 && mention.end <= len(updated) && updated[mention.start:mention.end] == mention.token {
			retained = append(retained, mention)
		}
	}
	return retained
}

func nativeMentionFiles(mentions []nativeMention, draft, text string) []openv2.PromptFile {
	typed := strings.TrimSpace(draft)
	if typed == "" || !strings.HasSuffix(text, typed) {
		return nil
	}
	prefix := len(text) - len(typed)
	if prefix > 0 && text[prefix-1] != '\n' {
		return nil
	}
	leading := len(draft) - len(strings.TrimLeftFunc(draft, unicode.IsSpace))
	files := make([]openv2.PromptFile, 0, len(mentions))
	for _, mention := range mentions {
		start, end := mention.start-leading, mention.end-leading
		if start < 0 || end < start || end > len(typed) || typed[start:end] != mention.token {
			continue
		}
		start, end = start+prefix, end+prefix
		uri := url.URL{Scheme: "file", Path: mention.file}
		files = append(files, openv2.PromptFile{URI: uri.String(), Name: path.Base(mention.file),
			Mention: &openv2.Mention{Start: utf16Units(text[:start]), End: utf16Units(text[:end]), Text: mention.token}})
	}
	return files
}

func utf16Units(text string) int {
	units := 0
	for _, r := range text {
		units++
		if r > 0xffff {
			units++
		}
	}
	return units
}
