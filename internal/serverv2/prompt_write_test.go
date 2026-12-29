package serverv2

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPromptWritePermissionsUseLocationDirectory(t *testing.T) {
	server, _ := newPromptRuntimeServer(t)
	project := t.TempDir()
	if _, err := runVCSGit(t.Context(), project, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(project, "notes")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	protected := filepath.Join(directory, "original.txt")
	if err := os.WriteFile(protected, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	location, err := json.Marshal(directory)
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "ses_nested_write_permission"
	callPromptAPI(t, server, "POST", "/api/session", fmt.Sprintf(`{
		"id": %q, "location": {"directory": %s}, "permissions": [
			{"action":"edit","resource":"original.txt","effect":"deny"},
			{"action":"edit","resource":"draft.txt","effect":"allow"}
		]}`, sessionID, location), http.StatusOK)
	row, err := server.prompts.writer.sessions.GetV2(t.Context(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	turn := promptExecution{runtime: server.prompts, row: row}
	tools := server.prompts.tools
	for _, test := range []struct {
		name  string
		input json.RawMessage
	}{
		{"edit", json.RawMessage(`{"path":"original.txt","oldString":"original","newString":"updated"}`)},
		{"write", json.RawMessage(`{"path":"original.txt","content":"updated\n"}`)},
	} {
		span := assistantSpan{ID: "call_" + test.name, State: &assistantToolState{Input: test.input}}
		if test.name == "edit" {
			_, _, err = tools.editFile(t.Context(), turn, "msg_file_permission", "build", &span)
		} else {
			_, _, err = tools.writeFile(t.Context(), turn, "msg_file_permission", "build", &span)
		}
		var fault promptFault
		if !errors.As(err, &fault) || fault.Type != "permission.rejected" || fault.Message != "Permission denied: edit" {
			t.Fatalf("%s: expected edit permission denial, got %v", test.name, err)
		}
	}
	if data, err := os.ReadFile(protected); err != nil || string(data) != "original\n" {
		t.Fatalf("protected file: got %q, %v", data, err)
	}
	span := assistantSpan{ID: "call_draft", State: &assistantToolState{
		Input: json.RawMessage(`{"path":"draft.txt","content":"draft\n"}`),
	}}
	if _, _, err := tools.writeFile(t.Context(), turn, "msg_file_permission", "build", &span); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(directory, "draft.txt")); err != nil || string(data) != "draft\n" {
		t.Fatalf("permitted file: got %q, %v", data, err)
	}
}

func TestInstallWritePreservesChangesMadeDuringApproval(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	for _, existing := range []string{"edit", "create"} {
		if existing == "edit" {
			if err := root.WriteFile(existing, []byte("original"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		before, err := readWritePreimage(root, existing)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile(existing, []byte("user edit"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := installFile(root, existing, strings.NewReader("model write"), before, true, nil); err == nil || !strings.Contains(err.Error(), "changed before approval") {
			t.Fatalf("%s: expected a changed file error, got %v", existing, err)
		}
		data, err := root.ReadFile(existing)
		if err != nil || string(data) != "user edit" {
			t.Fatalf("%s: user edit was lost: %q, %v", existing, data, err)
		}
	}
}
