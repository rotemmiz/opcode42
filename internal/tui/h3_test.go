package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestH3_SmartPaste_StagesLargePaste(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	big := "line1\nline2\nline3\nline4"
	m, _ = step(t, m, tea.PasteMsg{Content: big})
	if len(m.pasteParts) != 1 {
		t.Fatalf("pasteParts = %d, want 1", len(m.pasteParts))
	}
	if m.pasteParts[0].Text != big {
		t.Fatalf("staged text = %q", m.pasteParts[0].Text)
	}
	if m.input.Value() != "" {
		t.Fatalf("textarea should stay empty on smart paste, got %q", m.input.Value())
	}
	view := m.composerView()
	if !strings.Contains(view, "[Pasted ~4 lines]") {
		t.Fatalf("composerView missing paste chip, got %q", view)
	}
}

func TestH3_SmartPaste_SmallPasteInserts(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m, _ = step(t, m, tea.PasteMsg{Content: "hi"})
	if len(m.pasteParts) != 0 {
		t.Fatalf("small paste should not stage, got %d", len(m.pasteParts))
	}
	if m.input.Value() != "hi" {
		t.Fatalf("small paste should insert, got %q", m.input.Value())
	}
}

func TestH3_SmartPaste_DisabledInsertsFull(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m.pasteSummaryEnabled = false
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	big := "a\nb\nc\nd"
	m, _ = step(t, m, tea.PasteMsg{Content: big})
	if len(m.pasteParts) != 0 {
		t.Fatal("disabled summary should not stage")
	}
	if m.input.Value() != big {
		t.Fatalf("disabled summary should insert full text, got %q", m.input.Value())
	}
}

func TestH3_Submit_ExpandsPasteParts(t *testing.T) {
	m := NewV2(Config{URL: "http://x", SessionID: "ses_1"})
	defer m.Close()
	m.conn = Connected
	m.pasteParts = []pastePart{{Text: "one\ntwo\nthree", Lines: 3}}
	m.input.SetValue("and more")
	next, cmd := m.submit()
	m = next.(Model)
	attempt := m.nativePrompt
	if cmd == nil || attempt == nil || attempt.text != "one\ntwo\nthree\nand more" {
		t.Fatalf("submit should send the staged text followed by the draft: %+v", attempt)
	}
	if len(m.pasteParts) != 1 || m.input.Value() != "and more" {
		t.Fatal("staged text and draft should remain until admission")
	}
	m, _ = step(t, m, nativePromptMsg{client: m.native, attempt: attempt, applied: attempt.draft,
		admitted: openv2.InboxItem{ID: attempt.id, SessionID: "ses_1"}})
	if len(m.pasteParts) != 0 || m.input.Value() != "" {
		t.Fatal("admission should clear the submitted draft and staged text")
	}
}

func TestH3_CtrlC_ClearsPasteParts(t *testing.T) {
	m := NewV2(Config{URL: "http://x", Provider: "p", Model: "m", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.pasteParts = []pastePart{{Text: "a\nb\nc", Lines: 3}}
	m, _ = step(t, m, key("ctrl+c"))
	if len(m.pasteParts) != 0 {
		t.Fatal("ctrl+c should clear pasteParts")
	}
}

func TestH3_LongSingleLine_Stages(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	long := strings.Repeat("x", 151)
	m, _ = m.maybeSmartPaste(long)
	if len(m.pasteParts) != 1 || m.pasteParts[0].Lines != 1 {
		t.Fatalf("151-char line should stage as 1-line paste, got %+v", m.pasteParts)
	}
}
