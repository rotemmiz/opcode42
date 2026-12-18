package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/worktree"
)

func TestLocationReloadReleasesWatchesOnRebuildFailure(t *testing.T) {
	t.Setenv("OPENCODE_CONFIG_DIR", t.TempDir())
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	t.Setenv("OPENCODE_DISABLE_PROJECT_CONFIG", "")
	handler, _ := newPromptRuntimeServer(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := handler.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(handler.config.cwd, "opencode.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	callPromptAPI(t, handler, http.MethodGet, "/api/config", "", http.StatusOK)
	if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	callPromptAPI(t, handler, http.MethodPost, "/api/location/reload", "", http.StatusServiceUnavailable)
	if got := callPromptAPI(t, handler, http.MethodGet, "/api/debug/location", "", http.StatusOK); strings.TrimSpace(got) != "[]" {
		t.Fatalf("failed location still listed: %s", got)
	}
	handler.config.mu.Lock()
	defer handler.config.mu.Unlock()
	if len(handler.config.scopes) != 0 || len(handler.config.inputs) != 0 {
		t.Fatal("failed location retained configuration state or watches")
	}
}

func TestLocationDirectorySelection(t *testing.T) {
	const cwd = "/fixture/default"
	for _, tc := range []struct {
		name, query, header, want string
	}{
		{name: "defaults to cwd", want: cwd},
		{name: "ignores flat and unknown parameters", query: "directory=/flat&location[unknown]=/unknown", want: cwd},
		{name: "decodes query value", query: "location%5Bdirectory%5D=nested+%2B+%CE%BB", want: "nested + λ"},
		{name: "first value wins", query: "location[directory]=first&location[directory]=second", want: "first"},
		{name: "empty first value falls back to header", query: "location[directory]=&location[directory]=second", header: "/from+header", want: "/from+header"},
		{name: "query takes precedence over header", query: "location[directory]=query", header: "header", want: "query"},
		{name: "decodes header without converting plus to space", header: "nested%20+%20%CE%BB", want: "nested + λ"},
		{name: "preserves header on invalid escapes", header: "nested%20+%20%Q1", want: "nested%20+%20%Q1"},
		{name: "preserves header on invalid UTF-8", header: "%FF", want: "%FF"},
		{name: "replaces invalid query UTF-8", query: "location[directory]=%FF%FF%E1%80A", want: "���A"},
		{name: "preserves malformed query escapes and semicolons", query: "location[directory]=%XY%20;arg", want: "%XY ;arg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/location?"+tc.query, nil)
			req.Header.Set("X-Opencode-Directory", tc.header)
			if got := requestDirectory(req, cwd); got != tc.want {
				t.Fatalf("directory = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLocationReturnsCheckoutPathsAndFilesystemErrors(t *testing.T) {
	root := worktree.Resolve(t.TempDir())
	dir := filepath.Join(root, "nested + λ")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "symbolic alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := locationID("", "/sample/markerless"); got != "33fc87a8d7207bfed8c8e4c56fae4ba0b6f7ee68" {
		t.Fatalf("directory ID = %q", got)
	}
	handler := locationHandler(root, testProjectCatalog(t), newEventFeed(nil))
	for _, tc := range []struct {
		name, query, requested, project string
		status                          int
	}{
		{name: "no location", requested: root, project: root, status: 200},
		{name: "relative location", query: "location[directory]=nested+%2B+%CE%BB", requested: "nested + λ", project: dir, status: 200},
		{name: "symbolic link", query: queryLocationDirectory(alias), requested: alias, project: dir, status: 200},
		{name: "lexical normalization", query: "location[directory]=./missing/../nested+%2B+%CE%BB/", requested: "nested + λ", project: dir, status: 200},
		{name: "normalizes before symlink resolution", query: "location[directory]=symbolic+alias/../missing", requested: "missing", status: 404},
		{name: "empty first query value", query: "location[directory]=&location[directory]=missing", requested: root, project: root, status: 200},
		{name: "missing directory", query: "location[directory]=missing", requested: "missing", status: 404},
		{name: "invalid UTF-8", query: "location[directory]=%FF", requested: "�", status: 404},
		{name: "regular file", query: queryLocationDirectory(file), requested: file, status: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/location?"+tc.query, nil))
			if got := w.Result().Header.Get("Content-Type"); got != "application/json" {
				t.Fatalf("content type = %q", got)
			}
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			switch w.Code {
			case http.StatusOK:
				var got locationInfo
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				want := locationInfo{Directory: tc.requested, Project: locationProject{
					ID: locationID("", tc.project), Directory: tc.project, Canonical: tc.project,
				}}
				if got != want {
					t.Fatalf("response = %#v, want %#v", got, want)
				}
			case http.StatusNotFound:
				var got locationNotFound
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got.Tag != "LocationNotFoundError" || got.Message != "Location not found: "+tc.requested || got.Location["directory"] != tc.requested {
					t.Fatalf("unexpected missing response %#v", got)
				}
			case http.StatusInternalServerError:
				var got unexpectedError
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got.Tag != "UnknownError" || got.Message != "Server failed to handle the request. Check server logs for details." || !regexp.MustCompile(`^err_[a-f0-9]{8}$`).MatchString(got.Ref) {
					t.Fatalf("unexpected failure response %#v", got)
				}
			}
		})
	}
}

func TestLocationPublishesProjectDiscovery(t *testing.T) {
	cwd := worktree.Resolve(t.TempDir())
	catalog := testProjectCatalog(t)
	events := newEventFeed(nil)
	subscriber := events.subscribe(eventFilter{"project.updated": {}})
	defer events.unsubscribe(subscriber)
	handler := locationHandler(cwd, catalog, events)
	for range 2 {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/location", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("lookup status = %d: %s", w.Code, w.Body)
		}
	}
	projects, err := catalog.List(t.Context(), false)
	if err != nil || len(projects) != 1 {
		t.Fatalf("expected one saved project, got %v (%v)", projects, err)
	}
	if len(subscriber.frames) != 1 {
		t.Fatalf("expected one discovery event, got %d", len(subscriber.frames))
	}
	frame := bytes.TrimSpace(bytes.TrimPrefix(<-subscriber.frames, []byte("data: ")))
	var event struct {
		Type     string
		Location *sessionLocation
		Data     json.RawMessage
	}
	if err := json.Unmarshal(frame, &event); err != nil || event.Type != "project.updated" || event.Location == nil || event.Location.Directory != cwd {
		t.Fatalf("invalid discovery event: %s (%v)", frame, err)
	}
	want, err := json.Marshal(projects[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(event.Data, want) {
		t.Fatalf("event project = %s, want %s", event.Data, want)
	}
}

func TestLocationGitUsesTheExecutableFromPATH(t *testing.T) {
	directory := t.TempDir()
	git := filepath.Join(directory, "git")
	if err := os.WriteFile(git, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory)
	if command := locationGitCommand(t.Context(), directory, "--version"); command.Path != git {
		t.Fatalf("Git executable = %q, want %q", command.Path, git)
	}
}

func TestConcurrentLocationRequestsDiscoverGitOnce(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("the Git fixture requires a shell")
	}
	root := worktree.Resolve(t.TempDir())
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	trace := filepath.Join(bin, "trace")
	t.Setenv("OPCODE42_TEST_GIT_TRACE", trace)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	const git = `#!/bin/sh
case "$1" in
    rev-parse)
        printf 'discovery\n' >> "$OPCODE42_TEST_GIT_TRACE"
        sleep 0.2
        printf '.git\n.git\n%s\n' "$PWD"
        ;;
    remote) printf 'https://example.invalid/location-test.git\n' ;;
    *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(git), 0o700); err != nil {
		t.Fatal(err)
	}
	locations := &locationLifecycle{loaded: make(map[string]*liveLocation)}
	handler := locations.middleware(locationHandler(root, testProjectCatalog(t), newEventFeed(nil)))
	const clients = 12
	start := make(chan struct{})
	var ready, requests sync.WaitGroup
	ready.Add(clients)
	for range clients {
		requests.Go(func() {
			ready.Done()
			<-start
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/location", nil))
			if w.Code != http.StatusOK {
				t.Errorf("lookup status = %d: %s", w.Code, w.Body)
			}
		})
	}
	ready.Wait()
	close(start)
	requests.Wait()
	got, err := os.ReadFile(trace)
	if err != nil || string(got) != "discovery\n" {
		t.Fatalf("expected one Git discovery, got %q (%v)", got, err)
	}
}

func TestLocationGitIdentityAndCanonicalWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	root := worktree.Resolve(t.TempDir())
	checkout := filepath.Join(root, "main checkout")
	if err := os.Mkdir(checkout, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = checkout
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	assertProject := func(directory, id, projectDirectory, canonical string) {
		t.Helper()
		got := resolveLocationProject(context.Background(), directory)
		want := locationProject{ID: id, Directory: projectDirectory, Canonical: canonical, VCS: "git"}
		if got != want {
			t.Fatalf("project for %s = %#v, want %#v", directory, got, want)
		}
	}
	runGit("init", "--quiet")
	assertProject(checkout, locationID("", checkout), checkout, checkout)
	runGit("-c", "user.name=Location Test", "-c", "user.email=location@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "--quiet", "-m", "first")
	rootCommit := runGit("rev-parse", "HEAD")
	linked := filepath.Join(root, "linked checkout")
	runGit("worktree", "add", "--quiet", "--detach", linked, "HEAD")
	nested := filepath.Join(linked, "nested + λ")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	assertProject(nested, rootCommit, linked, checkout)
	cache := filepath.Join(checkout, ".git", "opencode")
	if err := os.WriteFile(cache, []byte("\nlegacy-id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertProject(nested, "legacy-id", linked, checkout)
	runGit("remote", "add", "origin", "user@EXAMPLE.test:org/repo.git")
	const remoteID = "341f31222ab12ce1f6a45302da848d3f6acc200d"
	assertProject(nested, remoteID, linked, checkout)
	runGit("remote", "set-url", "origin", "https://user:password@example.test:8443/org/repo.git/?q=1")
	assertProject(checkout, remoteID, checkout, checkout)
	runGit("remote", "set-url", "origin", "file:///local/repo.git")
	assertProject(nested, "legacy-id", linked, checkout)
	if err := os.WriteFile(cache, []byte("legacy\x00id"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertProject(nested, rootCommit, linked, checkout)
	if err := os.WriteFile(cache, []byte(strings.Repeat("a", 4097)), 0o600); err != nil {
		t.Fatal(err)
	}
	assertProject(nested, rootCommit, linked, checkout)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "symlink-target")
	if err := os.WriteFile(target, []byte("external-id"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, cache); err != nil {
		t.Fatal(err)
	}
	assertProject(nested, rootCommit, linked, checkout)
}

func queryLocationDirectory(directory string) string {
	return url.Values{"location[directory]": {directory}}.Encode()
}
