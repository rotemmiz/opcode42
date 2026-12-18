package tui

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestNativeSessionDraftAndSelectionsStayWithTheOwner(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_a"})
	m.screen = ScreenSession
	m.store.sessions = []Session{{ID: "ses_a"}, {
		ID: "ses_b", native: nativeSessionState{model: promptModel{Provider: "fixture", Model: "existing"}, agent: "plan"},
	}}
	m.input.SetValue("Review @report.txt")
	m.nativeMentions = []nativeMention{{start: 7, end: 18, token: "@report.txt", file: "report.txt"}}
	m.pendingFiles = []pendingFile{{Filename: "draft.png", URL: "data:image/png;base64,AA=="}}
	m.pasteParts = []pastePart{{Text: "pasted once", Lines: 3}}
	m.model, m.agent = promptModel{Provider: "fixture", Model: "local-pick"}, "build"
	m.nativeModelPicked, m.nativeAgentPicked = true, true
	m.revertMessageID = "msg_first"
	m = m.rememberNativeRevert("ses_a", "msg_first")

	m, _ = m.openSession("ses_b")
	if m.nativeModelPicked || m.nativeAgentPicked || m.model.Model != "existing" || m.agent != "plan" || m.revertMessageID != "" {
		t.Fatalf("session B inherited selection or revert: %+v %q %q", m.model, m.agent, m.revertMessageID)
	}
	if m.input.Value() != "" || len(m.pendingFiles)+len(m.nativeMentions)+len(m.pasteParts) != 0 {
		t.Fatal("session B inherited draft content from session A")
	}

	m, _ = m.openSession("ses_a")
	if m.input.Value() != "Review @report.txt" || len(m.pendingFiles) != 1 || len(m.nativeMentions) != 1 || len(m.pasteParts) != 1 {
		t.Fatal("session A did not restore the original draft and attachments")
	}
	if !m.nativeModelPicked || !m.nativeAgentPicked || m.model.Model != "local-pick" || m.agent != "build" || m.revertMessageID != "msg_first" {
		t.Fatal("session A did not restore its local choices and staged revert")
	}
}

func TestNativeSessionInfoCannotRestoreAnEarlierStagedRevert(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_review"})
	serverRow := nativeSession(openv2.Session{ID: "ses_review", Revert: &openv2.SessionRevert{MessageID: "msg_cut"}})
	m = m.applyNativeSessionState(serverRow)
	if m.revertMessageID != "msg_cut" {
		t.Fatal("session attach did not expose an existing staged revert")
	}
	read := nativeSessionInfoMsg{client: m.native, id: "ses_review", epoch: m.nativeHistoryEpoch,
		revision: m.nativeSessionRevision, session: serverRow}
	m = m.rememberNativeRevert("ses_review", "")
	m, _ = step(t, m, read)
	if m.revertMessageID != "" {
		t.Fatal("an earlier server read restored the cleared staged revert")
	}
}

func TestNativeParentAndChildCanReviewAnOwnedForm(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_root"})
	m.screen = ScreenSession
	m.store.sessions = []Session{{ID: "ses_root"}}
	m.nativeForms = []openv2.Form{{ID: "frm_decide", SessionID: "ses_child"}, {ID: "frm_other", SessionID: "ses_other"}}
	m, _ = step(t, m, nativeChildrenMsg{client: m.native, root: "ses_root",
		children: []Session{{ID: "ses_child", ParentID: "ses_root"}}})
	if form := m.pendingNativeForm(); form == nil || form.SessionID != "ses_child" {
		t.Fatalf("parent did not surface the direct child's pending form: %+v", form)
	}
	m, _ = m.openSession("ses_child")
	if form := m.pendingNativeForm(); form == nil || form.SessionID != "ses_child" {
		t.Fatalf("child could not open its own pending form: %+v", form)
	}
}

func TestNativeExternalFormShowsClipboardResult(t *testing.T) {
	m := openSes(NewV2(Config{URL: "http://localhost", NoOSC52: true}), "ses_review")
	m.nativeForms = []openv2.Form{{
		ID: "frm_review", SessionID: "ses_review", Title: "Review",
		Fields: []openv2.FormField{{Key: "link", Type: "external", URL: "https://example.invalid/review"}},
	}}
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m, cmd := step(t, m, tea.KeyPressMsg{Code: 'c', Text: "c"})
	if cmd == nil {
		t.Fatal("copy link did not start the clipboard command")
	}
	stale := cmd()
	m, cmd = step(t, m, tea.KeyPressMsg{Code: 'c', Text: "c"})
	if cmd == nil {
		t.Fatal("the second copy did not start the clipboard command")
	}
	m, _ = step(t, m, stale)
	if m.nativeForm.clipboard != nil {
		t.Fatal("an older clipboard request replaced the current request")
	}
	result := cmd()
	m, _ = step(t, m, result)
	if screen := m.View().Content; !strings.Contains(screen, "Review") ||
		!strings.Contains(screen, "clipboard copy is disabled") {
		t.Fatalf("form clipboard result missing from full screen:\n%s", screen)
	}

	m.nativeForms[0].ID = "frm_other"
	m, _ = step(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	m, _ = step(t, m, result)
	if m.nativeForm.clipboard != nil {
		t.Fatal("a clipboard result from the previous form was applied to the current form")
	}
}

func TestNativeCommandCompletionKeepsTheOtherSessionDraft(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_a", Directory: "/a"})
	m.store.sessions = []Session{{ID: "ses_a"}, {ID: "ses_b"}}
	m.input.SetValue("/fixture same draft")
	result := m.nativeCommandStart()
	m, _ = m.openSession("ses_b")
	m.input.SetValue("/fixture same draft")
	m.pendingFiles = []pendingFile{{Filename: "keep.png", URL: "data:image/png;base64,AQ=="}}
	m, _ = step(t, m, result)
	if m.input.Value() != "/fixture same draft" || len(m.pendingFiles) != 1 {
		t.Fatal("a completed command cleared another session's draft")
	}
	m, _ = m.openSession("ses_a")
	if m.input.Value() != "" {
		t.Fatal("a completed command returned as an unsent draft")
	}
}

func TestNativeShellRejectionKeepsTheDraftInShellMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/session/ses_a/shell" {
			t.Errorf("unexpected shell request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	m := NewV2(Config{URL: server.URL, SessionID: "ses_a"})
	defer m.Close()
	m.conn, m.shellMode = Connected, true
	m.input.SetValue("printf example")
	next, submit := m.submit()
	m, _ = step(t, next.(Model), submit())
	if !m.shellMode || m.input.Value() != "printf example" || m.nativeSending {
		t.Fatal("a rejected shell command must stay in shell mode so Enter can retry it")
	}
}

func TestNativePromptAdmissionConsumesOnlyTheUneditedOriginatingDraft(t *testing.T) {
	for _, edit := range []bool{false, true} {
		m := NewV2(Config{URL: "http://localhost", SessionID: "ses_a", Directory: "/a"})
		m.conn = Connected
		m.input.SetValue("sent draft")
		updated, _ := m.submit()
		m = updated.(Model)
		result := nativePromptMsg{client: m.native, attempt: m.nativePrompt, applied: m.nativePrompt.draft,
			admitted: openv2.InboxItem{ID: m.nativePrompt.id, SessionID: "ses_a"}}
		want := ""
		if edit {
			want = "new draft"
			m.input.SetValue(want)
		}
		m, _ = m.openSession("ses_b")
		m.input.SetValue("keep this too")
		m, _ = step(t, m, result)
		if m.input.Value() != "keep this too" {
			t.Fatal("a completed prompt cleared another session's draft")
		}
		m, _ = m.openSession("ses_a")
		if got := m.input.Value(); got != want {
			t.Errorf("originating draft after admission = %q, want %q", got, want)
		}
		m.Close()
	}
}

func TestNativeFirstPromptReconcilesPendingDecisionsAfterAdoptingSession(t *testing.T) {
	requests := make(chan string, 12)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[],"cursor":{}}`)
	}))
	defer server.Close()
	m := NewV2(Config{URL: server.URL, Directory: "/a"})
	defer m.Close()
	m.conn = Connected
	m.input.SetValue("first prompt")
	updated, _ := m.submit()
	m = updated.(Model)
	result := nativePromptMsg{client: m.native, attempt: m.nativePrompt, applied: m.nativePrompt.draft, created: &Session{ID: "ses_a", Directory: "/a"},
		admitted: openv2.InboxItem{ID: m.nativePrompt.id, SessionID: "ses_a"}}
	next, sync := step(t, m, result)
	if next.cfg.SessionID != "ses_a" || sync == nil {
		t.Fatal("the first prompt did not install the session and reconcile its state")
	}
	for _, cmd := range sync().(tea.BatchMsg) {
		cmd()
	}
	close(requests)
	seen := map[string]bool{}
	for path := range requests {
		seen[path] = true
	}
	if !seen["/api/permission/request"] || !seen["/api/form"] || !seen["/api/session/ses_a/message"] {
		t.Fatalf("post-admission reconciliation skipped pending decisions or history: %v", seen)
	}
}

func TestNativePromptRetriesRetainIDAcrossAnInterveningSession(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_a", Directory: "/a"})
	defer m.Close()
	m.conn = Connected
	m.input.SetValue("prompt A")
	next, _ := m.submit()
	m = next.(Model)
	first := m.nativePrompt
	m, _ = step(t, m, nativePromptMsg{client: m.native, attempt: first, err: errors.New("response lost")})

	m, _ = m.openSession("ses_b")
	m.input.SetValue("prompt B")
	next, _ = m.submit()
	m = next.(Model)
	second := m.nativePrompt
	m, _ = step(t, m, nativePromptMsg{client: m.native, attempt: second, applied: second.draft,
		admitted: openv2.InboxItem{ID: second.id, SessionID: "ses_b"}})

	m, _ = m.openSession("ses_a")
	next, _ = m.submit()
	if attempt := next.(Model).nativePrompt; attempt == nil || attempt.id != first.id {
		t.Fatalf("retry did not reuse the first admission ID: %+v", attempt)
	}
}

func TestNativeForkCompletionCannotReopenPreviousWorkspace(t *testing.T) {
	m := NewV2(Config{URL: "http://localhost", SessionID: "ses_a", Directory: "/a"})
	result := m.ownNativeRoute(forkedMsg{session: Session{ID: "ses_fork", Directory: "/a"}})
	m.cfg.Directory, m.cfg.SessionID = "/b", "ses_b"
	m.nativeHistoryEpoch++
	m, _ = step(t, m, result)
	if m.cfg.SessionID != "ses_b" || indexOfSession(m.store.sessions, "ses_fork") >= 0 {
		t.Fatal("a delayed fork was applied to a different workspace")
	}
}

func TestNativeMentionOffsetsIncludeStagedPaste(t *testing.T) {
	const before = "Pasted 🚀 context\n"
	const draft = "  Show @report.txt  "
	const mention = "@report.txt"
	files := nativeMentionFiles([]nativeMention{{start: 7, end: 7 + len(mention), file: "/scope/report.txt", token: mention}}, draft,
		before+"Show "+mention)
	if len(files) != 1 || files[0].Mention.Start != utf16Units(before+"Show ") ||
		files[0].Mention.End != utf16Units(before+"Show "+mention) {
		t.Fatalf("wrong mention offsets with a staged paste: %+v", files)
	}
}
