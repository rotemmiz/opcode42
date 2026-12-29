package serverv2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestVCSMetadataGitWorktrees(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	root := t.TempDir()
	main := filepath.Join(root, "main")
	linked := filepath.Join(root, "linked λ")
	detached := filepath.Join(root, "detached")
	unborn := filepath.Join(root, "unborn")
	routes := vcsRoutes{cwd: root}
	query := func(handler http.HandlerFunc, directory, query string, status int, want string) {
		t.Helper()
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/?"+queryLocationDirectory(directory)+query, nil)
		handler(response, request)
		if response.Code != status {
			t.Fatalf("in %q for %q: status = %d, want %d: %s", directory, query, response.Code, status, response.Body)
		}
		if want != "" {
			var got, expected any
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(want), &expected); err != nil {
				t.Fatal(err)
			}
			if status == http.StatusOK {
				expected = map[string]any{"location": map[string]any{"directory": directory}, "data": expected}
			}
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("in %q for %q: got %s, want %#v", directory, query, response.Body, expected)
			}
		}
	}
	git := func(directory, input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=VCS Test", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = directory
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(root, "", "init", "--quiet", "-b", "main", main)
	git(main, "", "commit", "--quiet", "--allow-empty", "-m", "base")
	git(main, "", "branch", "basis")
	git(main, "", "branch", "topic/Mixed")
	git(main, "", "remote", "add", "origin", filepath.Join(root, "offline-remote"))
	git(main, "", "update-ref", "refs/remotes/origin/main", "HEAD")
	git(main, "", "update-ref", "refs/remotes/origin/topic/RemoteMixed", "HEAD")
	git(main, "", "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	git(main, "", "worktree", "add", "--quiet", "-b", "topic/review", linked, "basis")
	git(main, "", "worktree", "add", "--quiet", "--detach", detached)
	git(root, "", "init", "--quiet", "-b", "main", unborn)
	nested := filepath.Join(linked, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}

	query(routes.get, nested, "", http.StatusOK, `{"provider":"git","branch":{"current":"topic/review","default":"main"}}`)
	query(routes.get, detached, "", http.StatusOK, `{"provider":"git","branch":{"default":"main"}}`)
	query(routes.get, unborn, "", http.StatusOK, `{"provider":"git","branch":{"current":"main"}}`)
	query(routes.get, root, "", http.StatusOK, `{"branch":{}}`)
	query(routes.base, main, "", http.StatusOK, `{"name":"main","ref":"refs/remotes/origin/main","source":"default"}`)
	query(routes.base, nested, "", http.StatusOK, `{"name":"basis","ref":"refs/heads/basis","source":"reflog"}`)
	query(routes.base, unborn, "", http.StatusOK, `null`)
	query(routes.base, root, "", http.StatusOK, `null`)
	const chooseBase = `{"_tag":"ServiceUnavailableError","service":"vcs","message":"Choose a review base"}`
	query(routes.base, detached, "", http.StatusServiceUnavailable, chooseBase)
	git(linked, "", "branch", "-m", "topic/renamed")
	query(routes.base, linked, "", http.StatusServiceUnavailable, chooseBase)

	query(routes.branches, nested, "&search=%E2%80%82mIxEd+&limit=0x2&offset=99", http.StatusOK, `["topic/Mixed","origin/topic/RemoteMixed"]`)
	query(routes.branches, nested, "&search=origin%2FHEAD", http.StatusOK, `[]`)
	query(routes.branches, root, "", http.StatusOK, `[]`)
	query(routes.branches, nested, "&limit=", http.StatusBadRequest,
		`{"_tag":"InvalidRequestError","kind":"Query","message":"Expected a value greater than 0\n  at [\"limit\"]"}`)
	query(routes.branches, nested, "&search=a&search=b", http.StatusBadRequest,
		`{"_tag":"InvalidRequestError","kind":"Query","message":"Expected string\n  at [\"search\"]"}`)
	query(routes.branches, filepath.Join(root, "missing"), "&limit=", http.StatusNotFound, "")

	var refs strings.Builder
	sha := git(main, "", "rev-parse", "HEAD")
	for index := range 110 {
		fmt.Fprintf(&refs, "create refs/heads/paging/%03d %s\n", index, sha)
	}
	git(main, refs.String(), "update-ref", "--stdin")
	for _, tc := range []struct {
		suffix string
		count  int
	}{
		{"", 50},
		{"&limit=300", 100},
	} {
		response := httptest.NewRecorder()
		routes.branches(response, httptest.NewRequest(http.MethodGet, "/?"+queryLocationDirectory(linked)+"&search=paging/"+tc.suffix, nil))
		var got vcsResponse[[]string]
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || len(got.Data) != tc.count || got.Data[0] != "paging/000" || got.Data[tc.count-1] != fmt.Sprintf("paging/%03d", tc.count-1) {
			t.Fatalf("list %q: status %d, want %d ordered branches: %s", tc.suffix, response.Code, tc.count, response.Body)
		}
	}
}
