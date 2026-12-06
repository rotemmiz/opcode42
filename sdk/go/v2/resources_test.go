package v2

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMCPAndSkillCatalogsUseNativeLocation(t *testing.T) {
	const locationSuffix = " Git + λ"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		user, password, authorized := req.BasicAuth()
		if req.Method != http.MethodGet || req.Header.Get("Accept") != "application/json" ||
			!authorized || user != "opencode" || password != "fixture-password" {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		query := req.URL.Query()
		directory := query.Get("location[directory]")
		workspace := strings.TrimSuffix(strings.TrimPrefix(directory, "/fixture/"), locationSuffix)
		if len(query) != 1 || directory != "/fixture/"+workspace+locationSuffix ||
			(workspace != "primary" && workspace != "secondary") {
			t.Errorf("unexpected resource scope: %q", req.URL.RawQuery)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		// These response shapes were observed using isolated stdio MCP servers on V2 2.4.5.
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/proxy/api/mcp":
			_, _ = fmt.Fprintf(w,
				`{"location":{"directory":%q},"data":[{"name":"fixture","status":{"status":"connected"}}]}`,
				directory)
		case "/proxy/api/mcp/resource":
			_, _ = fmt.Fprintf(w,
				`{"location":{"directory":%q},"data":{"resources":[{"server":"fixture","name":"notes","uri":%q,"description":"Synthetic notes","mimeType":"text/plain"}],"templates":[{"server":"fixture","name":"note","uriTemplate":%q,"mimeType":"text/plain"}]}}`,
				directory, "fixture://"+workspace+"/notes?q=literal%2Bvalue", "fixture://"+workspace+"/notes/{id}")
		case "/proxy/api/skill":
			name := workspace + "-skill"
			_, _ = fmt.Fprintf(w,
				`{"location":{"directory":%q},"data":[{"id":%q,"name":%q,"description":%q,"path":%q,"content":"\nFixture body.\n"},{"id":"opencode","name":"OpenCode","path":"skill://opencode/SKILL.md","content":""}]}`,
				directory, name, name, "Synthetic "+workspace+" skill", directory+"/.opencode/skills/"+name+"/SKILL.md")
		default:
			t.Errorf("unexpected path %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := New(server.URL+"/proxy/", Options{Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{"primary", "secondary"} {
		t.Run(workspace, func(t *testing.T) {
			directory := "/fixture/" + workspace + locationSuffix
			servers, err := client.MCPServers(t.Context(), directory)
			wantServer := MCPServer{Name: "fixture", Status: MCPStatus{Status: "connected"}}
			if err != nil || len(servers) != 1 || servers[0] != wantServer {
				t.Fatalf("MCPServers = %+v, %v", servers, err)
			}
			catalog, err := client.MCPResources(t.Context(), directory)
			if err != nil || len(catalog.Resources) != 1 || len(catalog.Templates) != 1 {
				t.Fatalf("MCPResources = %+v, %v", catalog, err)
			}
			wantResource := MCPResource{
				Server: "fixture", Name: "notes", URI: "fixture://" + workspace + "/notes?q=literal%2Bvalue",
				Description: "Synthetic notes", MIMEType: "text/plain",
			}
			wantTemplate := MCPResourceTemplate{
				Server: "fixture", Name: "note", URITemplate: "fixture://" + workspace + "/notes/{id}",
				MIMEType: "text/plain",
			}
			if catalog.Resources[0] != wantResource || catalog.Templates[0] != wantTemplate {
				t.Fatalf("unexpected catalog: %+v", catalog)
			}

			skills, err := client.Skills(t.Context(), directory)
			if err != nil || len(skills) != 2 {
				t.Fatalf("Skills = %+v, %v", skills, err)
			}
			name := workspace + "-skill"
			wantSkill := Skill{
				ID: name, Name: name, Description: "Synthetic " + workspace + " skill",
				Path: directory + "/.opencode/skills/" + name + "/SKILL.md", Content: "\nFixture body.\n",
			}
			if skills[0] != wantSkill || skills[1].Path != "skill://opencode/SKILL.md" {
				t.Fatalf("unexpected skills: %+v", skills)
			}
		})
	}
}
