package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// TestPermissionReplied_404Swallowed sends a permissionRepliedMsg carrying a
// 404 and asserts the status line is NOT set to the error string (plan 16 Bug 1).
// The optimistic clear already removed the entry from the UI; the 404 just
// confirms the daemon no longer has it.
func TestPermissionReplied_404Swallowed(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.store.permissions = []Permission{{ID: "per_gone", SessionID: "ses_1"}}
	m.permState = permSetReplying(m.permState, true)

	notFound := errors.New("POST /permission/per_gone/reply: status 404")
	next, _ := step(t, m, permissionRepliedMsg{id: "per_gone", err: notFound})

	if strings.Contains(next.status, "404") || strings.Contains(next.status, "failed") {
		t.Fatalf("404 should be swallowed silently; status=%q", next.status)
	}
	if next.permState.replying {
		t.Fatal("permState.replying should be cleared after a 404")
	}
	if len(next.store.permissions) != 0 {
		t.Fatalf("the stale permission should be cleared on 404; got %+v", next.store.permissions)
	}
}

// TestQuestionReplied_404Swallowed is the question-side counterpart: a 404 on
// reply/reject is swallowed silently and the question is cleared.
func TestQuestionReplied_404Swallowed(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.store.questions = []Question{{ID: "qst_gone", SessionID: "ses_1", Questions: []QuestionInfo{{Question: "q"}}}}
	m.qBody = questionSetReplying(m.qBody, true, false)

	notFound := errors.New("POST /question/qst_gone/reply: status 404")
	next, _ := step(t, m, questionRepliedMsg{id: "qst_gone", err: notFound})

	if strings.Contains(next.status, "404") || strings.Contains(next.status, "failed") {
		t.Fatalf("404 should be swallowed silently; status=%q", next.status)
	}
	if next.qBody.replying {
		t.Fatal("qBody.replying should be cleared after a 404")
	}
	if len(next.store.questions) != 0 {
		t.Fatalf("the stale question should be cleared on 404; got %+v", next.store.questions)
	}
	if next.qBody.tab != 0 || next.qBody.answers != nil {
		t.Fatalf("question state should be reset on 404; tab=%d answers=%+v", next.qBody.tab, next.qBody.answers)
	}
}

// TestPermissionReplied_Non404StillSurfaces asserts a non-404 error still keeps
// the request and surfaces the status — only 404 is swallowed.
func TestPermissionReplied_Non404StillSurfaces(t *testing.T) {
	m := New(Config{URL: "http://x"})
	m.store.permissions = []Permission{{ID: "per_x", SessionID: "ses_1"}}
	m.permState = permSetReplying(m.permState, true)

	serverErr := errors.New("POST /permission/per_x/reply: status 500")
	next, _ := step(t, m, permissionRepliedMsg{id: "per_x", err: serverErr})

	if !strings.Contains(next.status, "500") || !strings.Contains(next.status, "failed") {
		t.Fatalf("non-404 should surface in status; got %q", next.status)
	}
	if next.permState.replying {
		t.Fatal("permState.replying should be cleared so the user can retry")
	}
	if len(next.store.permissions) != 1 || next.store.permissions[0].ID != "per_x" {
		t.Fatalf("non-404 should KEEP the request for retry; got %+v", next.store.permissions)
	}
}

// TestQuestionsReconciled_ResetsActiveQuestionState asserts that when a
// reconcile replaces the store and the active question disappears, the
// per-request answer state (qBody.tab/answers/replying) is reset so the overlay
// closes cleanly instead of pointing at a vanished request.
func TestQuestionsReconciled_ResetsActiveQuestionState(t *testing.T) {
	m := openSes(New(Config{URL: "http://x"}), "ses_1")
	m.store.questions = []Question{{ID: "qst_active", SessionID: "ses_1", Questions: []QuestionInfo{{Question: "q"}}}}
	m.qBody = questionBodyState{tab: 1, answers: [][]string{{"a1"}}, replying: true}

	// Reconcile returns an empty list — the active question is gone.
	next, _ := step(t, m, questionsReconciledMsg{questions: nil})

	if len(next.store.questions) != 0 {
		t.Fatalf("questions should be replaced to empty; got %+v", next.store.questions)
	}
	if next.qBody.tab != 0 || next.qBody.answers != nil || next.qBody.replying {
		t.Fatalf("active-question state should be reset; tab=%d answers=%+v replying=%v",
			next.qBody.tab, next.qBody.answers, next.qBody.replying)
	}
}

// --- helpers ---

// collectMsgs runs a (possibly batched) tea.Cmd in a goroutine and gathers the
// leaf messages that arrive within the timeout. Blocking leaves (e.g.
// listenCmd on an empty stream) never produce a message and are left running;
// the caller closes the stream / cancels the context to release them. Used for
// reconcile assertions where the interesting leaves (the two GETs) complete
// quickly. The 300ms cap is plenty for an in-process httptest round-trip and
// keeps the test gate fast.
func collectMsgs(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil {
		return nil
	}
	out := make(chan tea.Msg, 16)
	var walk func(c tea.Cmd)
	walk = func(c tea.Cmd) {
		if c == nil {
			return
		}
		msg := c()
		switch v := msg.(type) {
		case tea.BatchMsg:
			for _, sub := range v {
				go walk(sub)
			}
		case nil:
		default:
			out <- v
		}
	}
	go walk(cmd)
	var got []tea.Msg
	timer := time.After(300 * time.Millisecond)
	for {
		select {
		case m := <-out:
			got = append(got, m)
		case <-timer:
			return got
		}
	}
}
