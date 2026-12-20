package serverv2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/rotemmiz/opcode42/internal/config"
)

func TestV2CommandCatalog(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{
		"command":{"legacy":{"template":"legacy template"}},
		"commands":{
			"review-fixture":{"template":"Write the workspace review fixture file.","description":"Apply the fixture edit","agent":"build","model":{"providerID":"fixture","model":"scripted","variant":"fast"},"subagent":true},
			"without-description":{"template":"first"},
			"empty-description":{"template":"second","description":""}
		}
	}`)
	commandsDir := filepath.Join(directory, ".opencode", "commands")
	if err := os.MkdirAll(commandsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commandsDir, "review-fixture.md"), []byte("Ignored Markdown template"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commandsDir, "markdown.md"), []byte("---\ndescription: Markdown description\n---\nMarkdown template"), 0o644); err != nil {
		t.Fatal(err)
	}
	commands, err := loadV2Commands(directory, config.V2Loader{})
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]v2Command, len(commands))
	for _, command := range commands {
		byName[command.Name] = command
	}
	if command := byName["review-fixture"]; command.Template != "Write the workspace review fixture file." || command.Agent != "build" ||
		command.Model != "fixture/scripted#fast" || !command.Subtask || byName["legacy"].Template != "legacy template" ||
		byName["markdown"].Template != "Markdown template" {
		t.Fatalf("unexpected command definitions: %+v", byName)
	}

	routes := catalogRoutes{cwd: directory}
	recorder := httptest.NewRecorder()
	routes.commands(recorder, httptest.NewRequest(http.MethodGet, "/api/command?"+url.Values{
		"location[directory]": {directory},
	}.Encode(), nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("catalog HTTP %d: %s", recorder.Code, recorder.Body)
	}
	var response struct {
		Location sessionLocation
		Data     []map[string]string
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Location.Directory != directory || len(response.Data) != len(commands) || response.Data[0]["name"] != "init" {
		t.Fatalf("unexpected catalog envelope: %+v", response)
	}
	for _, item := range response.Data {
		description, present := item["description"]
		_, name := item["name"]
		if !name || len(item) > 2 || len(item) == 2 && !present {
			t.Errorf("unexpected public command fields: %v", item)
		}
		switch item["name"] {
		case "review-fixture":
			if description != "Apply the fixture edit" {
				t.Errorf("unexpected fixture description: %v", item)
			}
		case "without-description":
			if present {
				t.Errorf("unexpected description: %v", item)
			}
		case "empty-description":
			if !present || description != "" {
				t.Errorf("missing explicit empty description: %v", item)
			}
		}
	}
}
