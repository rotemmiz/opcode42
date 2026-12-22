package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

func TestFilterSlash_BuiltinsFirstByPrefix(t *testing.T) {
	daemon := []slashItem{{name: "/init", kind: slashDaemon}, {name: "/newthing", kind: slashDaemon}}

	got := filterSlash("new", daemon)
	if len(got) != 2 || got[0].name != "/new" || got[1].name != "/newthing" {
		t.Fatalf("filterSlash(new) should be [/new (builtin), /newthing (daemon)], got %+v", got)
	}
	if all := filterSlash("", daemon); len(all) != len(builtinCommands)+len(daemon) {
		t.Fatalf("empty query should list everything, got %d", len(all))
	}
	if none := filterSlash("zzz", daemon); len(none) != 0 {
		t.Fatalf("no-match query should be empty, got %+v", none)
	}
}

func TestSlashArguments(t *testing.T) {
	cases := map[string]string{
		"/review":          "",
		"/review pr":       "pr",
		"/review  pr main": "pr main",
		"/init":            "",
		"/cmd\targ":        "arg",
	}
	for in, want := range cases {
		if got := slashArguments(in); got != want {
			t.Errorf("slashArguments(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRefreshAutocomplete_OpenFilterClose(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.commands = []slashItem{{name: "/init", desc: "setup", kind: slashDaemon}}

	m.input.SetValue("/")
	m, _ = m.refreshAutocomplete()
	if !m.ac.open || len(m.ac.items) == 0 {
		t.Fatal("typing / should open the popup with all commands")
	}

	m.input.SetValue("/mod")
	m, _ = m.refreshAutocomplete()
	if !m.ac.open || m.ac.items[0].name != "/models" {
		t.Fatalf("/mod should filter to /models, got %+v", m.ac.items)
	}

	m.input.SetValue("hello")
	m, _ = m.refreshAutocomplete()
	if m.ac.open {
		t.Fatal("non-slash text should close the popup")
	}

	// Arguments after the command word keep the popup on that command.
	m.input.SetValue("/init now")
	m, _ = m.refreshAutocomplete()
	if !m.ac.open || m.ac.items[0].name != "/init" {
		t.Fatalf("/init now should still match /init, got %+v", m.ac.items)
	}
}

func TestSlash_TypeNavTabEsc(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})

	m, _ = step(t, m, key("/")) // opens; sel 0 = /new
	if !m.ac.open {
		t.Fatal("typing / should open the popup")
	}
	before := m.ac.sel
	m, _ = step(t, m, key("down"))
	if m.ac.sel != before+1 {
		t.Fatalf("down should move selection, got %d", m.ac.sel)
	}
	m, _ = step(t, m, key("up"))
	if m.ac.sel != before {
		t.Fatalf("up should move selection back, got %d", m.ac.sel)
	}
	m, _ = step(t, m, key("tab")) // complete the selected /new
	if m.input.Value() != "/new " || m.ac.open {
		t.Fatalf("tab should complete to %q and close the popup, got %q open=%v", "/new ", m.input.Value(), m.ac.open)
	}
}

func TestSlash_EnterRunsBuiltinModels(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.serverVersion = "2.4.5"
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.input.SetValue("/models")
	m, _ = m.refreshAutocomplete()
	next, cmd := step(t, m, key("enter"))
	if next.modal != modalModels || cmd == nil {
		t.Fatalf("/models enter should open the model switcher, modal=%v cmd=%v", next.modal, cmd != nil)
	}
	if next.ac.open || next.input.Value() != "" {
		t.Fatal("accepting should close the popup and clear the composer")
	}
}

type commandFixtureTransport http.HandlerFunc

func (handle commandFixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response := httptest.NewRecorder()
	handle(response, request)
	return response.Result(), nil
}

func TestSlash_EnterRunsDaemonCommand(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session string
		cold    bool
	}{
		{name: "open session", session: "ses_existing"},
		{name: "new session"},
		{name: "typed before catalog in open session", session: "ses_existing", cold: true},
		{name: "typed before catalog in new session", cold: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantSession := tc.session
			if wantSession == "" {
				wantSession = "ses_created"
			}
			transport := commandFixtureTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				switch r.URL.Path {
				case "/api/session":
					if tc.session != "" {
						t.Error("command created a session despite an open session")
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"data": Session{ID: wantSession}})
				case "/api/session/" + wantSession + "/command":
					var args struct{ Name, Text string }
					if err := json.NewDecoder(r.Body).Decode(&args); err != nil || args.Name != "review" || args.Text != "pr" {
						t.Errorf("command payload = %+v, %v", args, err)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected command path: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			const endpoint = "http://fixture"
			client, err := openv2.New(endpoint, openv2.Options{HTTPClient: &http.Client{Transport: transport}})
			if err != nil {
				t.Fatal(err)
			}
			m := NewV2(Config{URL: endpoint, SessionID: tc.session})
			m.native = client
			m.conn = Connected
			if tc.cold {
				m.serverVersion = "2.4.5"
			} else {
				m.commands = []slashItem{{name: "/review", kind: slashDaemon}}
			}
			m.input.SetValue("/review pr")
			m, _ = m.refreshAutocomplete()
			m, cmd := step(t, m, key("enter"))
			if cmd == nil || m.ac.open || m.input.Value() != "/review pr" {
				t.Fatalf("command should close the popup and keep the draft while admission is pending: %q", m.input.Value())
			}
			result := cmd().(nativeCommandMsg)
			if result.err != nil {
				t.Fatal(result.err)
			}
			m, _ = step(t, m, result)
			if m.input.Value() != "" || m.cfg.SessionID != wantSession {
				t.Fatalf("command admission should clear the draft and keep the owning session: %q, %q", m.input.Value(), m.cfg.SessionID)
			}
		})
	}
}

func TestSlashLoadsCatalogOnEditAndDropsLateResults(t *testing.T) {
	transport := commandFixtureTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/command" ||
			r.URL.Query().Get("location[directory]") != "/workspace/one" {
			t.Errorf("unexpected command catalog request: %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"name":"fixture","description":"Workspace action"}]}`))
	})
	m := NewV2(Config{URL: "http://fixture", Directory: "/workspace/one"})
	m.native, _ = openv2.New(m.cfg.URL, openv2.Options{HTTPClient: &http.Client{Transport: transport}})
	m.serverVersion = "2.4.5"
	m.input.SetValue("ordinary draft")
	m, cmd := m.refreshAutocomplete()
	if cmd != nil {
		t.Fatal("ordinary drafts must leave the command catalog cold")
	}
	m.input.SetValue("/fi")
	m, cmd = m.refreshAutocomplete()
	if cmd == nil {
		t.Fatal("typing slash text must request the workspace command catalog")
	}
	m.input.SetValue("/fix")
	m, duplicate := m.refreshAutocomplete()
	if duplicate != nil {
		t.Fatal("typing while the catalog loads must reuse the current request")
	}
	result := cmd().(nativeCommandsMsg)
	other := m
	other.cfg.Directory = "/workspace/two"
	other, _ = other.nativeCommandsResult(result)
	if other.ac.open || other.commands != nil {
		t.Fatal("catalog results must stay in their owning workspace")
	}
	dismissed, _ := step(t, m, key("esc"))
	dismissed, _ = dismissed.nativeCommandsResult(result)
	if dismissed.ac.open {
		t.Fatal("a late result must respect Escape")
	}
	m, _ = m.nativeCommandsResult(result)
	if !m.ac.open || m.ac.items[0].name != "/fixture" {
		t.Fatalf("expected the catalog to refresh the current query, got %+v", m.ac)
	}
}

func TestTypedSlashFallbackRequiresCommandMissAndUnchangedDraft(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		edit, send bool
	}{
		{name: "unknown command", kind: "CommandNotFoundError", send: true},
		{name: "route not found", kind: "NotFound"},
		{name: "changed draft", kind: "CommandNotFoundError", edit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewV2(Config{URL: "http://fixture", SessionID: "ses_existing"})
			m.conn = Connected
			m.input.SetValue("/missing as plain text")
			result := m.nativeCommandStart()
			result.fallbackPrompt = true
			result.err = &openv2.HTTPError{StatusCode: http.StatusNotFound, Kind: tc.kind}
			if tc.edit {
				m.input.SetValue("different text")
			}
			next, _ := m.nativeCommandResult(result)
			attempt := next.(Model).nativePrompt
			if (attempt != nil) != tc.send || attempt != nil && attempt.text != "/missing as plain text" {
				t.Fatalf("unexpected fallback: %+v", attempt)
			}
		})
	}
}

func TestAutocompleteView_EmptyWhenClosed(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	if m.autocompleteView() != "" {
		t.Fatal("popup view should be empty when closed")
	}
	m.input.SetValue("/")
	m, _ = m.refreshAutocomplete()
	if m.autocompleteView() == "" {
		t.Fatal("popup view should render when open")
	}
}

// TestAutocompleteView_AlignedDescriptions pins slash rows so descriptions
// start on the same column (name padded to max+2, matching opencode).
func TestAutocompleteView_AlignedDescriptions(t *testing.T) {
	m := NewV2(Config{URL: "http://x", SessionID: "ses_1"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	m.commands = []slashItem{
		{name: "/new", desc: "Start a new session", kind: slashBuiltin},
		{name: "/sessions", desc: "Switch session", kind: slashBuiltin},
		{name: "/help", desc: "Keybindings", kind: slashBuiltin},
	}
	m.input.SetValue("/")
	m, _ = m.refreshAutocomplete()
	// Restrict to our three so alignment is deterministic.
	m.ac.items = m.commands

	plain := stripANSI(m.autocompleteView())
	cols := make([]int, 0, 3)
	for _, line := range strings.Split(plain, "\n") {
		line = strings.TrimRight(line, " ")
		if !strings.Contains(line, "/") {
			continue
		}
		// Find description start: first non-space after the padded name field.
		// Names are padded to len("/sessions")+2 = 11; desc follows immediately.
		idx := strings.Index(line, "Start ")
		if idx < 0 {
			idx = strings.Index(line, "Switch ")
		}
		if idx < 0 {
			idx = strings.Index(line, "Keybindings")
		}
		if idx < 0 {
			continue
		}
		cols = append(cols, idx)
	}
	if len(cols) < 2 {
		t.Fatalf("expected ≥2 description columns, got %v in %q", cols, plain)
	}
	for i := 1; i < len(cols); i++ {
		if cols[i] != cols[0] {
			t.Fatalf("descriptions not aligned: cols=%v\n%s", cols, plain)
		}
	}
}

// TestAutocompleteView_MatchesInputBarWidth pins "/" menu width = composer
// barWidth (opencode autocomplete width = anchor.width).
func TestAutocompleteView_MatchesInputBarWidth(t *testing.T) {
	m := NewV2(Config{URL: "http://x", SessionID: "ses_1"})
	m.screen = ScreenSession
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	m.input.SetValue("/")
	m, _ = m.refreshAutocomplete()
	ac := m.autocompleteView()
	if ac == "" {
		t.Fatal("expected open slash popup")
	}
	got := lipgloss.Width(ac)
	want := m.barWidth()
	if got != want {
		t.Fatalf("slash popup width = %d, want barWidth %d", got, want)
	}
	if m.acPopupX() != streamGutter {
		t.Fatalf("acPopupX = %d, want streamGutter %d", m.acPopupX(), streamGutter)
	}
}
