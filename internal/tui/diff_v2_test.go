package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestNativeRevertCommitDiscardsEarlierHistoryPage(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_revert"})
	read := nativeHistoryMsg{
		client: m.native, session: "ses_revert", requested: "before-commit", cursor: "older",
		epoch: m.nativeHistoryEpoch,
		items: []wireWithParts{{Info: Message{ID: "msg_discarded", Role: "user"}}},
	}
	m = m.resetNativeHistoryAfterRevert("ses_revert")
	m, _ = step(t, m, read)
	if len(m.store.messages["ses_revert"]) != 0 || m.nativeHistoryCursor != "" {
		t.Fatalf("pre-commit page restored discarded history: %+v", m.store.messages["ses_revert"])
	}
}

func TestNativeReopenedDiffDiscardsPreviousTurn(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_review"})
	m, _ = m.openNativeTurnDiff("msg_first")
	first := m.diff.gen
	m, _ = step(t, m, tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape}))
	m, _ = m.openNativeTurnDiff("msg_second")
	m, _ = step(t, m, m.ownNativeRoute(diffLoadedMsg{gen: first,
		files: []SnapshotFileDiff{{File: "wrong-turn.txt"}}}))
	if !m.diff.loading || len(m.diff.files) != 0 {
		t.Fatalf("new reviewer received previous turn's diff: %+v", m.diff.files)
	}
	m, _ = step(t, m, m.ownNativeRoute(diffLoadedMsg{gen: m.diff.gen,
		files: []SnapshotFileDiff{{File: "selected-turn.txt"}}}))
	if m.diff.loading || len(m.diff.files) != 1 || m.diff.files[0].File != "selected-turn.txt" {
		t.Fatalf("selected turn diff did not render: %+v", m.diff.files)
	}
}
