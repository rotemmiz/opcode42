package serverv2

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExactEditPreservesUniformCRLF(t *testing.T) {
	input := "previous\r\nfind\r\nfind\r\nfollowing\r\n"
	if _, _, err := replaceEditText("text", input, "find\n", "replace\n", false); err == nil || !strings.Contains(err.Error(), "Found 2 matches") {
		t.Fatalf("ambiguous edit returned %v", err)
	}
	content, count, err := replaceEditText("text", input, "find\n", "replace\n", true)
	if err != nil || count != 2 || content != "previous\r\nreplace\r\nreplace\r\nfollowing\r\n" {
		t.Fatalf("replaceAll produced %q (%d), %v", content, count, err)
	}
	content, count, err = replaceEditText("text", input, "previous\r\n", "previous\n", false)
	if err != nil || count != 1 || content != "previous\nfind\r\nfind\r\nfollowing\r\n" {
		t.Fatalf("explicit line-ending change produced %q (%d), %v", content, count, err)
	}
}

func TestEditTextFallbackPreservesOriginalRanges(t *testing.T) {
	tests := []struct {
		name, source, old, replacement, want, failure string
		replaceAll                                    bool
		count                                         int
	}{
		{name: "punctuation", source: "λ — it’s ready\n", old: "- it's", replacement: "is",
			want: "λ is ready\n", count: 1},
		{name: "exact before folded", source: "a - b\na — b\n", old: "a - b", replacement: "x",
			want: "x\na — b\n", count: 1},
		{name: "ambiguous", source: "a — b\na – b\n", old: "a - b", replacement: "x",
			failure: "Found 2 matches"},
		{name: "all folded matches", source: "a — b\na – b\n", old: "a - b", replacement: "x",
			want: "x\nx\n", count: 2, replaceAll: true},
		{name: "line suffix", source: "before\nheading \t\n  text   \nafter\n", old: "heading\n  text", replacement: "changed",
			want: "before\nchanged\nafter\n", count: 1},
		{name: "CRLF and next whitespace-only line", source: "heading \t\r\n  text   \r\n \t\r\nafter\r\n",
			old: "heading\n  text\n", replacement: "changed\n", want: "changed\r\n \t\r\nafter\r\n", count: 1},
		{name: "fuzzy requires whole line", source: "prefix heading \t\n  text   \nafter\n", old: "heading\n  text",
			replacement: "changed", failure: "Could not find oldString"},
		{name: "punctuation before whitespace fallback", source: "X — Y\nX – Y  \n", old: "X - Y\n",
			replacement: "changed\n", want: "changed\nX – Y  \n", count: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, count, err := replaceEditText("fixture.txt", tt.source, tt.old, tt.replacement, tt.replaceAll)
			if tt.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tt.failure) {
					t.Fatalf("got %q, %d, %v; want %q failure", got, count, err, tt.failure)
				}
				return
			}
			if err != nil || count != tt.count || got != tt.want {
				t.Fatalf("got %q, %d, %v; want %q, %d", got, count, err, tt.want, tt.count)
			}
		})
	}
}

func TestEditMixedLineEndings(t *testing.T) {
	tests := []struct {
		name, source, old, replacement, want string
		count                                int
		replaceAll                           bool
	}{
		{"keep line ending", "top\r\nline\noutside\r\n", "top\nline\n", "top\nupdated\n", "top\r\nupdated\noutside\r\n", 1, false},
		{"insert between anchors", "heading\r\nbrief\nkeep\r\nend\n", "brief\nkeep\n", "inserted\nbrief\nkeep\n",
			"heading\r\ninserted\nbrief\nkeep\r\nend\n", 1, false},
		{"duplicate line tie", "a\r\nb\nb\r\na\nrest\r\n", "a\nb\nb\na\n", "b\na\n", "b\na\nrest\r\n", 1, false},
		{"map each occurrence", "section\r\nvalue\nsection\nvalue\r\n", "section\nvalue\n", "section\nchanged\n",
			"section\r\nchanged\nsection\nchanged\r\n", 2, true},
		{"trim a mixed match", "title\r\n \nbody   \r\nend\n", "title\n\nbody\n", "title\nupdated\nbody\n",
			"title\r\nupdated\nbody\r\nend\n", 1, false},
		{"explicit changes use exact bytes", "first\r\nbody\nlast\r\n", "first\r\n", "first\n", "first\nbody\nlast\r\n", 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, count, err := replaceEditText("fixture.txt", tt.source, tt.old, tt.replacement, tt.replaceAll)
			if err != nil || count != tt.count || got != tt.want {
				t.Fatalf("got %q, %d, %v; want %q, %d", got, count, err, tt.want, tt.count)
			}
		})
	}
	if _, _, err := replaceEditText("fixture.txt", "first\r\nbody\nfirst\nbody\r\n", "first\r\nbody\n", "updated\nbody\n", false); err == nil || !strings.Contains(err.Error(), "Found 2 matches") {
		t.Fatalf("mixed line-ending aliases should remain ambiguous, got %v", err)
	}
}

func TestEditMixedLineEndingAlignmentBudget(t *testing.T) {
	budget := 1
	_, err := preserveEditEndings("fixture.txt", "first\r\nsecond\n", "updated\nchanged\n", "\n", &budget)
	if err == nil || !strings.Contains(err.Error(), "Split the edit into smaller sections") {
		t.Fatalf("alignment beyond the budget returned %v", err)
	}
}

func TestEditRetainsLongMixedLineEndingContext(t *testing.T) {
	half := strings.Repeat("keep A\r\nkeep B\n", 550)
	for _, tt := range []struct{ name, prefix, suffix string }{
		{"beginning", "", half + half},
		{"middle", half, half},
		{"end", half + half, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := tt.prefix + "original\r\n" + tt.suffix
			normalize := func(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }
			want := tt.prefix + "updated\r\n" + tt.suffix
			got, count, err := replaceEditText("fixture.txt", source, normalize(source), normalize(want), false)
			if err != nil || count != 1 || got != want {
				t.Fatalf("long edit returned %d replacements, %v; content matches: %t", count, err, got == want)
			}
		})
	}

	// A tied alignment can move which ending survives when the new line
	// also occurs in the suffix.
	budget := 1
	if _, err := preserveEditEndings("fixture.txt", "first\r\nsecond\n", "second\nsecond\n", "\n", &budget); err == nil {
		t.Fatal("a possible alignment tie must use the bounded general case")
	}
}

func TestEditDoesNotOverwriteChangesMadeDuringApproval(t *testing.T) {
	server, _ := newPromptRuntimeServer(t)
	const sessionID = "ses_edit_stale"
	const route = "/api/session/" + sessionID
	callPromptAPI(t, server, "POST", "/api/session", `{"id":"`+sessionID+`","permissions":[{"action":"edit","resource":"record.txt","effect":"ask"}]}`, http.StatusOK)
	row, err := server.prompts.writer.sessions.GetV2(t.Context(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	turn := promptExecution{runtime: server.prompts, row: row, automation: t.Context()}
	path := filepath.Join(turn.directory(), "record.txt")
	if err := os.WriteFile(path, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	span := assistantSpan{ID: "call_edit_stale", State: &assistantToolState{
		Input: json.RawMessage(`{"path":"record.txt","oldString":"original","newString":"agent edit"}`),
	}}
	settled := make(chan error, 1)
	go func() {
		_, _, err := server.prompts.tools.editFile(t.Context(), turn, "msg_edit_stale", "build", &span)
		settled <- err
	}()
	request := waitForShellPermission(t, server, route)
	if err := os.WriteFile(path, []byte("user edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	callPromptAPI(t, server, "POST", route+"/permission/"+request.ID+"/reply", `{"decision":"once"}`, http.StatusNoContent)
	select {
	case err := <-settled:
		if err == nil || err.Error() != "The file changed before approval" {
			t.Fatalf("edit returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("edit did not settle after approval")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "user edit\n" {
		t.Fatalf("edit lost the user's changes: %q, %v", data, err)
	}
}
