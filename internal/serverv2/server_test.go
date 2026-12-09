package serverv2

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rotemmiz/opcode42/internal/auth"
	"github.com/rotemmiz/opcode42/internal/engine/runstate"
	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

func TestInfoReportsListenerAndProcess(t *testing.T) {
	tmp := t.TempDir()
	alias := filepath.Join(t.TempDir(), "tmp")
	if err := os.Symlink(tmp, alias); err != nil {
		t.Fatal(err)
	}
	setTemporaryRoot(t, alias)
	db := testServerStorage(t)
	h, err := New(Options{
		Version:    "test-build",
		Address:    &net.TCPAddr{IP: net.IPv6loopback, Port: 43128},
		Cwd:        t.TempDir(),
		Projects:   project.NewCatalog(db),
		Sessions:   session.NewStore(db),
		Runs:       runstate.New(),
		Transcript: transcript.NewStore(db),
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://untrusted.test/api/info/", nil)
	req.Header.Set("X-Forwarded-Host", "forwarded.test")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("discovery status %d, content type %q", w.Code, w.Header().Get("Content-Type"))
	}
	var info struct {
		serverInfo
		Capabilities json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	hostname, _ := os.Hostname()
	if info.Version != "test-build" || info.PID != os.Getpid() || info.Hostname != hostname {
		t.Fatalf("unexpected daemon identity: %+v", info)
	}
	if len(info.Capabilities) != 0 || !slices.Equal(info.URLs, []string{"http://[::1]:43128"}) {
		t.Fatalf("unexpected capabilities or URLs: %+v", info)
	}
	wantTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if info.Paths.Tmp != filepath.Join(wantTmp, "opencode") {
		t.Fatalf("reported tmp %q is outside the expected directory %q", info.Paths.Tmp, wantTmp)
	}
	if fi, err := os.Stat(info.Paths.Tmp); err != nil || !fi.IsDir() {
		t.Fatalf("reported tmp %q is not a directory: %v", info.Paths.Tmp, err)
	}
}

func TestDiscoveryAuthenticationAndRouting(t *testing.T) {
	setTemporaryRoot(t, t.TempDir())
	const password = "fixture:secret"
	token := base64.StdEncoding.EncodeToString([]byte("opencode:" + password))
	basic := "Basic " + token
	encoded := url.QueryEscape(token)
	db := testServerStorage(t)
	h, err := New(Options{
		Version:    "test-build",
		Auth:       auth.Config{Username: "opencode", Password: password},
		Address:    &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 43129},
		Cwd:        t.TempDir(),
		Projects:   project.NewCatalog(db),
		Sessions:   session.NewStore(db),
		Runs:       runstate.New(),
		Transcript: transcript.NewStore(db),
	})
	if err != nil {
		t.Fatal(err)
	}
	navigate, cors, empty := "navigate", "cors", ""
	for _, tc := range []struct {
		name, method, path, authorization string
		fetchMode                         *string
		wantStatus                        int
		wantChallenge                     bool
	}{
		{"no credentials", "GET", "/api/info", "", nil, 401, true},
		{"browser navigation", "GET", "/api/info", "", &navigate, 401, true},
		{"browser fetch", "GET", "/api/info", "", &cors, 401, false},
		{"empty mode header", "GET", "/api/info", "", &empty, 401, false},
		{"wrong Basic", "GET", "/api/info", "Basic aW52YWxpZA==", nil, 401, true},
		{"valid Basic", "GET", "/api/info", basic, nil, 200, false},
		{"valid lowercase scheme", "GET", "/api/info", "basic\t" + token, nil, 200, false},
		{"token takes precedence", "GET", "/api/info?auth_token=" + encoded, "Basic invalid", nil, 200, false},
		{"bad token first", "GET", "/api/info?auth_token=bad&auth_token=" + encoded, basic, nil, 401, true},
		{"empty token first", "GET", "/api/info?auth_token=&auth_token=bad", basic, nil, 200, false},
		{"malformed escaping", "GET", "/api/info?auth_token=%%", basic, nil, 401, true},
		{"literal semicolon", "GET", "/api/info?auth_token=" + encoded + ";", basic, nil, 401, true},
		{"token with newline", "GET", "/api/info?auth_token=%0A" + encoded, basic, nil, 401, true},
		{"unknown area requires auth", "GET", "/legacy/path", "", nil, 401, true},
		{"no V1 fallback", "GET", "/global/health", basic, nil, 404, false},
		{"method mismatch requires auth", "POST", "/api/info", "", nil, 401, true},
		{"method mismatch is empty 404", "POST", "/api/info", basic, nil, 404, false},
		{"HEAD follows GET", "HEAD", "/api/info", basic, nil, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", tc.authorization)
			if tc.fetchMode != nil {
				req.Header.Set("Sec-Fetch-Mode", *tc.fetchMode)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body %s", w.Code, tc.wantStatus, w.Body)
			}
			challenge := w.Header().Get("WWW-Authenticate")
			if (tc.wantChallenge && challenge != auth.BasicChallenge) || (!tc.wantChallenge && challenge != "") {
				t.Fatalf("unexpected challenge %q", challenge)
			}
			if w.Code == http.StatusUnauthorized {
				if w.Header().Get("Content-Type") != "application/json" ||
					w.Body.String() != `{"_tag":"UnauthorizedError","message":"Authentication required"}` {
					t.Fatalf("unexpected unauthorized response: %v %s", w.Header(), w.Body)
				}
			}
			if w.Code == http.StatusNotFound && (w.Body.Len() != 0 || w.Header().Get("Allow") != "") {
				t.Fatalf("unexpected missing route response: %v %s", w.Header(), w.Body)
			}
		})
	}
}

func setTemporaryRoot(t *testing.T, directory string) {
	t.Helper()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, directory)
	}
}

func testProjectCatalog(t *testing.T) *project.Catalog {
	t.Helper()
	return project.NewCatalog(testServerStorage(t))
}

func testServerStorage(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
