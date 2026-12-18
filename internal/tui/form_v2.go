package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativeFormsMsg struct {
	client   *openv2.Client
	location string
	revision uint64
	pending  []openv2.Form
	err      error
}

type nativeFormSettledMsg struct {
	client *openv2.Client
	id     string
	owner  string
	err    error
}

type nativeFormClipboardMsg struct {
	client   *openv2.Client
	id       string
	owner    string
	revision uint64
	write    clipboardWriteMsg
}

type nativeFormEditor struct {
	id                string
	owner             string
	values            *formStateV2
	field             int
	option            int
	editing           bool
	input             textinput.Model
	busy              bool
	error             string
	clipboard         *clipboardWriteMsg
	clipboardRevision uint64
}

func (m Model) requestNativeForms() tea.Cmd {
	if m.native == nil || m.cfg.SessionID == "" {
		return nil
	}
	directory := m.promptDirectory()
	return func() tea.Msg {
		pending, err := m.native.Forms(m.ctx, directory)
		return nativeFormsMsg{client: m.native, location: directory, revision: m.nativeFormRevision, pending: pending, err: err}
	}
}

func (m Model) nativeFormsResult(msg nativeFormsMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.location != m.promptDirectory() || msg.err != nil {
		return m, nil
	}
	if msg.revision != m.nativeFormRevision {
		return m, m.requestNativeForms()
	}
	m.nativeForms = msg.pending
	return m.rerenderFull(), nil
}

func (m Model) pendingNativeForm() *openv2.Form {
	scope := m.pendingScopeIDs()
	for i := range m.nativeForms {
		if scope[m.nativeForms[i].SessionID] {
			return &m.nativeForms[i]
		}
	}
	return nil
}

func (m Model) nativeFormFrame(event openv2.Event) Model {
	switch event.Type {
	case "form.created":
		var data struct {
			Form openv2.Form `json:"form"`
		}
		if json.Unmarshal(event.Data, &data) != nil || data.Form.ID == "" || !m.pendingScopeIDs()[data.Form.SessionID] {
			return m
		}
		m.nativeForms = upsertByID(m.nativeForms, data.Form, func(form openv2.Form) string { return form.ID })
	case "form.cancelled", "form.replied":
		var data struct {
			ID      string `json:"id"`
			Session string `json:"sessionID"`
		}
		if json.Unmarshal(event.Data, &data) != nil || !m.pendingScopeIDs()[data.Session] {
			return m
		}
		m = m.removeNativeForm(data.Session, data.ID)
	default:
		return m
	}
	m.nativeFormRevision++
	return m.rerenderFull()
}

func (m Model) removeNativeForm(owner, id string) Model {
	m.nativeForms = slices.DeleteFunc(m.nativeForms, func(form openv2.Form) bool {
		return form.ID == id && form.SessionID == owner
	})
	if m.nativeForm.id == id && m.nativeForm.owner == owner {
		m.nativeForm = nativeFormEditor{}
	}
	return m
}

func (m Model) editorForNativeForm(form *openv2.Form) nativeFormEditor {
	if form.ID == m.nativeForm.id && form.SessionID == m.nativeForm.owner {
		return m.nativeForm
	}
	return nativeFormEditor{id: form.ID, owner: form.SessionID, values: newFormStateV2(*form), input: textinput.New()}
}

func (m Model) handleNativeFormKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	form := m.pendingNativeForm()
	if form == nil {
		return m, nil
	}
	editor := m.editorForNativeForm(form)
	if editor.busy {
		return m, nil
	}
	fields := editor.values.VisibleFields()
	if editor.field > len(fields) {
		editor.field = len(fields)
	}
	editor.error = ""
	editor.clipboard = nil
	editor.clipboardRevision++
	key := msg.String()
	var cmd tea.Cmd
	if editor.editing && editor.field < len(fields) {
		switch key {
		case "esc":
			editor.editing = false
			editor.input.Blur()
		case "enter":
			field := fields[editor.field]
			var value any = editor.input.Value()
			if field.Type == "multiselect" {
				previous, _ := editor.values.Value(field.Key)
				choices, _ := previous.([]string)
				custom := strings.TrimSpace(editor.input.Value())
				if custom != "" && !slices.Contains(choices, custom) {
					choices = append(choices, custom)
				}
				value = choices
			}
			if err := editor.values.Set(field.Key, value); err != nil {
				editor.error = err.Error()
			} else {
				editor.editing = false
				editor.input.Blur()
			}
		default:
			editor.input, cmd = editor.input.Update(msg)
		}
		m.nativeForm = editor
		return m.rerenderFull(), cmd
	}
	switch key {
	case "tab", "shift+tab":
		delta := 1
		if key == "shift+tab" {
			delta = -1
		}
		editor.field = (editor.field + delta + len(fields) + 1) % (len(fields) + 1)
		editor.option = 0
	case "esc":
		editor.busy = true
		cmd = m.settleNativeForm(form.SessionID, form.ID, nil)
	default:
		if editor.field < len(fields) {
			cmd = m.editNativeFormField(&editor, fields[editor.field], key)
		} else if key == "enter" {
			answer, err := editor.values.Answer()
			if err != nil {
				editor.error = err.Error()
				var fieldError *formFieldError
				if errors.As(err, &fieldError) {
					if index := slices.IndexFunc(fields, func(field openv2.FormField) bool { return field.Key == fieldError.Key }); index >= 0 {
						editor.field, editor.option = index, 0
					}
				}
			} else {
				editor.busy = true
				cmd = m.settleNativeForm(form.SessionID, form.ID, answer)
			}
		}
	}
	m.nativeForm = editor
	return m.rerenderFull(), cmd
}

func (m Model) editNativeFormField(editor *nativeFormEditor, field openv2.FormField, key string) tea.Cmd {
	value, _ := editor.values.Value(field.Key)
	set := func(value any) {
		if err := editor.values.Set(field.Key, value); err != nil {
			editor.error = err.Error()
		}
	}
	if field.Type == "external" && key == "c" && field.URL != "" {
		result := nativeFormClipboardMsg{client: m.native, id: editor.id, owner: editor.owner, revision: editor.clipboardRevision}
		enabled := m.osc52Enabled
		return func() tea.Msg {
			msg := result
			msg.write.err = writeClipboard(field.URL, enabled)
			return msg
		}
	}
	if field.Type == "boolean" || field.Type == "external" {
		switch key {
		case "space", "enter":
			checked, _ := value.(bool)
			set(!checked)
		case "y", "n":
			set(key == "y")
		}
		return nil
	}
	if len(field.Options) > 0 && (key != "e" || !field.Custom) {
		editor.option = min(editor.option, len(field.Options)-1)
		switch key {
		case "left", "up":
			editor.option = (editor.option + len(field.Options) - 1) % len(field.Options)
		case "right", "down":
			editor.option = (editor.option + 1) % len(field.Options)
		case "space", "enter":
			selected := field.Options[editor.option].Value
			if field.Type == "multiselect" {
				prior, _ := value.([]string)
				choices := slices.Clone(prior)
				if slices.Contains(choices, selected) {
					choices = slices.DeleteFunc(choices, func(choice string) bool { return choice == selected })
				} else {
					choices = append(choices, selected)
				}
				set(choices)
			} else {
				set(selected)
			}
		}
		return nil
	}
	if key == "enter" || (key == "e" && field.Custom) {
		editor.input.Placeholder = field.Placeholder
		if field.Type == "multiselect" {
			editor.input.SetValue("")
		} else {
			editor.input.SetValue(nativeFormValue(value))
		}
		editor.input.CursorEnd()
		editor.editing = true
		return editor.input.Focus()
	}
	return nil
}

func nativeFormValue(value any) string {
	if value == nil {
		return ""
	}
	if list, ok := value.([]string); ok {
		return strings.Join(list, ", ")
	}
	return fmt.Sprint(value)
}

func (m Model) settleNativeForm(owner, id string, answer map[string]any) tea.Cmd {
	return func() tea.Msg {
		var err error
		if answer == nil {
			err = m.native.CancelForm(m.ctx, owner, id)
		} else {
			err = m.native.ReplyForm(m.ctx, owner, id, answer)
		}
		return nativeFormSettledMsg{client: m.native, owner: owner, id: id, err: err}
	}
}

func (m Model) nativeFormSettled(msg nativeFormSettledMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native {
		return m, nil
	}
	if msg.err != nil {
		if m.nativeForm.id == msg.id && m.nativeForm.owner == msg.owner {
			m.nativeForm.busy = false
			m.nativeForm.error = msg.err.Error()
		}
		return m.rerenderFull(), m.requestNativeForms()
	}
	m = m.removeNativeForm(msg.owner, msg.id)
	m.nativeFormRevision++
	return m.rerenderFull(), nil
}

func (m Model) nativeFormClipboardResult(msg nativeFormClipboardMsg) Model {
	form := m.pendingNativeForm()
	if msg.client != m.native || form == nil || msg.id != form.ID || msg.owner != form.SessionID ||
		m.nativeForm.id != msg.id || m.nativeForm.owner != msg.owner || m.nativeForm.clipboardRevision != msg.revision {
		return m
	}
	m.nativeForm.clipboard = &msg.write
	return m.rerenderFull()
}

func (m Model) nativeFormView() string {
	form := m.pendingNativeForm()
	if form == nil {
		return ""
	}
	editor := m.editorForNativeForm(form)
	fields := editor.values.VisibleFields()
	index := min(editor.field, len(fields))
	lines := []string{m.styles.Base.Bold(true).Render(form.Title)}
	if index < len(fields) {
		field := fields[index]
		label := field.Title
		if label == "" {
			label = field.Key
		}
		value, _ := editor.values.Value(field.Key)
		lines = append(lines, fmt.Sprintf("%d/%d  %s", index+1, len(fields), label))
		if field.Description != "" {
			lines = append(lines, field.Description)
		}
		switch {
		case editor.editing:
			lines = append(lines, editor.input.View())
		case field.Type == "external":
			hint := "space toggle · c copy link"
			if editor.clipboard != nil {
				kind, text := editor.clipboard.feedback()
				hint = text
				if kind == toastError {
					hint = m.styles.Ink(m.styles.P.Red).Render(text)
				}
			}
			lines = append(lines, field.URL, "Acknowledged: "+nativeFormValue(value), hint)
		case len(field.Options) > 0:
			option := field.Options[min(editor.option, len(field.Options)-1)]
			hint := "←/→ options · space choose"
			if field.Custom {
				hint += " · e custom"
			}
			lines = append(lines, option.Label+"  ·  value: "+nativeFormValue(value), hint)
		default:
			lines = append(lines, "Value: "+nativeFormValue(value), "enter edit or toggle")
		}
	} else {
		lines = append(lines, "Enter to submit")
	}
	if editor.busy {
		lines = append(lines, "Sending decision…")
	} else if editor.error != "" {
		lines = append(lines, m.styles.Ink(m.styles.P.Red).Render(editor.error))
	}
	lines = append(lines, "tab fields · esc cancel")
	return lipgloss.NewStyle().Background(m.styles.P.BgElev).Width(max(12, m.contentWidth())).Render(strings.Join(lines, "\n"))
}
