package serverv2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWorkspaceFind(t *testing.T) {
	startup, scoped := t.TempDir(), t.TempDir()
	if output, err := exec.Command("git", "init", "--quiet", scoped).CombinedOutput(); err != nil {
		t.Fatalf("initialize workspace: %v\n%s", err, output)
	}
	for file, text := range map[string]string{
		filepath.Join(startup, "outside-other.txt"): "",
		filepath.Join(scoped, "outside.txt"):        "",
		filepath.Join(scoped, "outside-ignore.txt"): "",
		filepath.Join(scoped, ".gitignore"):         "outside-ignore.txt\n",
	} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, query string
		status      int
		want        []filesystemEntry
	}{
		{"Android file lookup", "query=outside&type=file&limit=8", http.StatusOK, []filesystemEntry{{"outside.txt", "file"}}},
		{"no matches", "query=zyxyuo&type=file", http.StatusOK, []filesystemEntry{}},
		{"directory root", "query=&type=directory", http.StatusOK, []filesystemEntry{{"/", "directory"}}},
		{"missing query", "type=file", http.StatusBadRequest, nil},
		{"duplicate type", "query=outside&type=file&type=directory", http.StatusBadRequest, nil},
		{"zero limit", "query=outside&limit=0", http.StatusBadRequest, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet,
				"/api/fs/find?"+tc.query+"&location%5Bdirectory%5D="+url.QueryEscape(scoped), nil)
			filesystemRoutes{cwd: startup}.find(response, request)
			if response.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", response.Code, tc.status, response.Body)
			}
			if tc.status != http.StatusOK {
				return
			}
			var got filesystemEntries
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Location.Directory != scoped || !reflect.DeepEqual(got.Data, tc.want) {
				t.Fatalf("got %#v, want location %s and entries %#v", got, scoped, tc.want)
			}
		})
	}
}
