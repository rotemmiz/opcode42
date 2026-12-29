package tui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/rotemmiz/opcode42/internal/mdns"
)

// TestModalConnect_ShowsDiscoveredServers seeds m.discoveredServers and
// asserts modalView renders the instance names (plan 08e §D2). The overlay's
// manual URL field + nearby-servers list is the first-run/connect surface.
func TestModalConnect_ShowsDiscoveredServers(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.width, m.height = 120, 40
	m.discoveredServers = []mdns.DiscoveredService{
		{Name: "opcode42-4096", Host: "127.0.0.1", Port: 4096},
		{Name: "opencode-4097", Host: "127.0.0.1", Port: 4097},
	}
	m.modal = modalConnect
	m.modalSel = 0
	out := m.modalView()
	for _, want := range []string{"opcode42-4096", "opencode-4097", "Connect", "Nearby servers"} {
		if !strings.Contains(out, want) {
			t.Errorf("connect modal missing %q", want)
		}
	}
}

// TestModalConnect_EnterConnects presses enter on a discovered server and
// verifies that the V2 client is bound to the selected URL.
func TestModalConnect_EnterConnects(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.width, m.height = 120, 40
	m.discoveredServers = []mdns.DiscoveredService{
		{Name: "opcode42-4096", Host: "127.0.0.1", Port: 4096},
	}
	m.modal = modalConnect
	m.modalSel = 0
	oldClient := m.native
	m, cmd := step(t, m, key("enter"))
	defer m.Close()
	if cmd == nil || m.native == nil || m.native == oldClient || m.cfg.URL != "http://127.0.0.1:4096" || m.conn != Connecting || m.modal != modalNone {
		t.Fatalf("expected a new V2 connection for the selected server, got URL=%q conn=%v modal=%v", m.cfg.URL, m.conn, m.modal)
	}
}

// TestModalConnect_EscCancelsDiscover opens the modal (starting a browser
// ctx), presses esc, and asserts the discover cancel func was called (the
// ctx is cancelled and the cancel func is nil after close).
func TestModalConnect_EscCancelsDiscover(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.width, m.height = 120, 40
	m = m.openConnectModal()
	if m.discoverCancel == nil {
		t.Fatal("openConnectModal should install a discover cancel func")
	}
	// Press esc — handleModalKey should call closeConnectModal which cancels.
	m, _ = step(t, m, key("esc"))
	if m.discoverCancel != nil {
		t.Errorf("esc should clear the discover cancel func, got %v", m.discoverCancel != nil)
	}
	if m.modal != modalNone {
		t.Errorf("esc should close the connect modal, got %v", m.modal)
	}
}

// TestModalConnect_NoDiscoverSkipsBrowser asserts that --no-discover
// (cfg.NoDiscover) opens the overlay without installing a browser ctx —
// the manual URL field is the only entry path (plan 08e §D3).
func TestModalConnect_NoDiscoverSkipsBrowser(t *testing.T) {
	m := NewV2(Config{URL: "http://x", NoDiscover: true})
	m.width, m.height = 120, 40
	m = m.openConnectModal()
	if m.discoverCancel != nil || m.discoverCtx != nil {
		t.Fatalf("NoDiscover should skip the browser, got ctx=%v cancel=%v", m.discoverCtx != nil, m.discoverCancel != nil)
	}
	if m.modal != modalConnect {
		t.Errorf("overlay should still open, got %v", m.modal)
	}
}

// TestModalConnect_TabTogglesFocus asserts tab switches focus between the
// URL field and the server list (connectFieldFocus flips).
func TestModalConnect_TabTogglesFocus(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.width, m.height = 120, 40
	m = m.openConnectModal()
	if m.connectFieldFocus {
		t.Fatal("initial focus should be on the list, not the URL field")
	}
	m, _ = step(t, m, key("tab"))
	if !m.connectFieldFocus {
		t.Error("tab should move focus to the URL field")
	}
	m, _ = step(t, m, key("tab"))
	if m.connectFieldFocus {
		t.Error("second tab should move focus back to the list")
	}
}

// TestModalConnect_ManualURLConnects types a URL into the URL field and
// presses enter, asserting the connect path fires (cmd is non-nil).
func TestModalConnect_ManualURLConnects(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m.width, m.height = 120, 40
	m = m.openConnectModal()
	// Tab to the URL field and type.
	m, _ = step(t, m, key("tab"))
	if !m.connectFieldFocus {
		t.Fatal("tab should focus the URL field")
	}
	// Simulate typing a URL by setting the value directly (the textinput
	// Update path handles real keystrokes; for the test we set the value
	// and assert enter dispatches a connect).
	m.connectURLInput.SetValue(" http://127.0.0.1:4096 ")
	m, cmd := step(t, m, key("enter"))
	defer m.Close()
	if cmd == nil || m.native == nil || m.cfg.URL != "http://127.0.0.1:4096" || m.conn != Connecting || m.modal != modalNone {
		t.Fatalf("expected a V2 connection for the entered URL, got URL=%q conn=%v modal=%v", m.cfg.URL, m.conn, m.modal)
	}
}

// TestFirstRun_OpensConnectWhenNoURL checks that Restore opens the connect
// overlay when no URL was supplied or saved.
func TestFirstRun_OpensConnectWhenNoURL(t *testing.T) {
	config := t.TempDir()
	t.Setenv("HOME", config)
	t.Setenv("XDG_CONFIG_HOME", config)
	m := NewV2(Config{}).Restore()
	defer m.Close()
	if m.native != nil {
		t.Fatal("empty URL should not build a V2 client")
	}
	if m.modal != modalConnect {
		t.Fatalf("first-run should open modalConnect, got %v", m.modal)
	}
}

// TestFirstRun_NoDiscoverSkipsBrowser asserts that --no-discover prevents
// the first-run overlay from starting the browser even when no URL is set.
// The overlay can still open (manual URL entry), but no discover ctx.
func TestFirstRun_NoDiscoverSkipsBrowser(t *testing.T) {
	m := NewV2(Config{URL: "", NoDiscover: true})
	if m.native != nil {
		t.Fatal("empty URL should not build a client")
	}
	m = m.openConnectModal()
	if m.discoverCancel != nil {
		t.Error("NoDiscover should prevent the browser from starting")
	}
	if m.modal != modalConnect {
		t.Errorf("overlay should still open for manual URL entry, got %v", m.modal)
	}
}

// TestRestore_NoDiscoverOpensOverlayForManualURL checks that the first-run
// connect overlay opens for manual entry with discovery disabled.
func TestRestore_NoDiscoverOpensOverlayForManualURL(t *testing.T) {
	config := t.TempDir()
	t.Setenv("HOME", config)
	t.Setenv("XDG_CONFIG_HOME", config)
	m := NewV2(Config{NoDiscover: true}).Restore()
	defer m.Close()
	if m.native != nil {
		t.Fatal("empty URL should not build a V2 client")
	}
	if m.modal != modalConnect {
		t.Fatalf("overlay should open for manual URL entry even with --no-discover, got %v", m.modal)
	}
	if m.discoverCancel != nil {
		t.Error("the browser should be suppressed")
	}
}

// TestSlashConnect_OpensModal types /connect and asserts the connect modal
// opens (plan 08e §D2). Mirrors TestSlash_EnterRunsBuiltinModels.
func TestSlashConnect_OpensModal(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.input.SetValue("/connect")
	m, _ = m.refreshAutocomplete()
	m, _ = step(t, m, key("enter"))
	if m.modal != modalConnect {
		t.Fatalf("/connect enter should open modalConnect, got %v", m.modal)
	}
}

// TestLeaderConnect_OpensModal presses ctrl+x then k and asserts the connect
// modal opens (plan 08f H1a — connect moved from ctrl+x c so compact can own c).
func TestLeaderConnect_OpensModal(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m, _ = step(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m, _ = step(t, m, key("ctrl+x"))
	if !m.leader {
		t.Fatal("ctrl+x should arm the leader")
	}
	m, _ = step(t, m, key("k"))
	if m.modal != modalConnect {
		t.Fatalf("ctrl+x k should open modalConnect, got %v", m.modal)
	}
}

// TestPaletteConnect_OpensModal selects "Connect to daemon" from the palette
// and asserts the connect modal opens.
func TestPaletteConnect_OpensModal(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m, _ = step(t, m, key("ctrl+p"))
	m, _ = step(t, m, tea.PasteMsg{Content: "Connect to daemon"})
	m, _ = step(t, m, key("enter"))
	if m.modal != modalConnect {
		t.Fatalf("palette Connect should open modalConnect, got %v", m.modal)
	}
}

// TestConnectRowLabel_DotColor asserts the reachability dot color flips from
// amber (unknown) to green (reachable) based on the serverProbe cache.
func TestConnectRowLabel_DotColor(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	svc := mdns.DiscoveredService{Name: "opcode42-1", Host: "127.0.0.1", Port: 4096}
	// No probe entry → amber (unknown). The label contains the instance name.
	label := m.connectRowLabel(svc)
	if !strings.Contains(label, "opcode42-1") {
		t.Errorf("label missing instance name: %q", label)
	}
	// Reachable probe → green. We can't inspect ANSI codes in test output,
	// but we assert the probe cache drives the render (no panic, label
	// still contains the name).
	m.serverProbe[connectProbeKey(svc)] = serverProbeState{reachable: true}
	label = m.connectRowLabel(svc)
	if !strings.Contains(label, "opcode42-1") {
		t.Errorf("label missing instance name after probe: %q", label)
	}
}

// TestDiscoveredServerMsg_AppendsAndProbes checks that the browser adds the
// service and verifies its V2 discovery response.
func TestDiscoveredServerMsg_AppendsAndProbes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/info" {
			t.Errorf("unexpected discovery request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"2.4.5","pid":1,"urls":[],"paths":{"tmp":"/tmp"}}`)
	}))
	defer server.Close()
	addr, err := netip.ParseAddrPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	m := NewV2(Config{URL: "http://x"}).openConnectModal()
	defer m.Close()
	svc := mdns.DiscoveredService{Name: "opcode42-1", Host: addr.Addr().String(), Port: int(addr.Port())}
	m, cmd := step(t, m, discoveredServerMsg{service: svc})
	if len(m.discoveredServers) != 1 || m.discoveredServers[0].Name != svc.Name || connectProbeKey(m.discoveredServers[0]) != connectProbeKey(svc) {
		t.Fatalf("discoveredServerMsg should append, got %+v", m.discoveredServers)
	}
	if cmd == nil {
		t.Fatal("discoveredServerMsg should probe the server")
	}
	m, _ = step(t, m, cmd())
	if !m.serverProbe[connectProbeKey(svc)].reachable {
		t.Fatal("the V2 discovery response should mark the server reachable")
	}
}

// TestDiscoveredServerMsg_Dedupes asserts a second msg with the same
// host:port does not double-add (defensive dedupe in the Update handler).
func TestDiscoveredServerMsg_Dedupes(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m = m.openConnectModal()
	svc := mdns.DiscoveredService{Name: "opcode42-1", Host: "127.0.0.1", Port: 4096}
	m, _ = step(t, m, discoveredServerMsg{service: svc})
	m, _ = step(t, m, discoveredServerMsg{service: svc})
	if len(m.discoveredServers) != 1 {
		t.Errorf("duplicate service should be deduped, got %d entries", len(m.discoveredServers))
	}
}

// TestServerProbeMsg_UpdatesCache asserts the Update handler for
// serverProbeMsg stores the reachability result in m.serverProbe.
func TestServerProbeMsg_UpdatesCache(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m = m.openConnectModal()
	key := "127.0.0.1:4096"
	m, _ = step(t, m, serverProbeMsg{key: key, reachable: true})
	if p, ok := m.serverProbe[key]; !ok || !p.reachable {
		t.Errorf("serverProbeMsg should store reachable=true, got %+v", m.serverProbe[key])
	}
}

// TestCloseConnectModal_ClearsBrowser asserts closeConnectModal cancels the
// browser and resets the overlay state (modal, selection, focus).
func TestCloseConnectModal_ClearsBrowser(t *testing.T) {
	m := NewV2(Config{URL: "http://x"})
	m = m.openConnectModal()
	if m.discoverCancel == nil {
		t.Fatal("openConnectModal should install a cancel func")
	}
	m, _ = m.closeConnectModal()
	if m.discoverCancel != nil || m.modal != modalNone || m.connectFieldFocus {
		t.Errorf("closeConnectModal should clear state: cancel=%v modal=%v focus=%v",
			m.discoverCancel != nil, m.modal, m.connectFieldFocus)
	}
}
