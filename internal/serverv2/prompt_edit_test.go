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
