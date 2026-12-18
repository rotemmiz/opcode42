package tui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNativeConnectionDoesNotReusePasswordOnAnotherEndpoint(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("the previous endpoint's password was sent to the destination")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"2.4.5","pid":1,"urls":[],"paths":{"tmp":"/tmp"}}`)
	}))
	defer destination.Close()
	m := NewV2(Config{URL: "http://127.0.0.1:1", Password: "first-endpoint-password"})
	m, _, err := m.bindNativeURL(destination.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.native.Info(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestNativeConnectDoesNotRestartForInvalidOrSameEndpoint(t *testing.T) {
	m := NewV2(Config{URL: "http://first.test", NoDiscover: true, SessionID: "ses_a", Fork: true})
	defer m.Close()
	m.conn = Connected
	m.cfg.Fork = false
	m = m.openConnectModal()
	proposed, cmd := m.connectTo("://")
	invalid := proposed.(Model)
	if cmd != nil || invalid.native != m.native || invalid.ctx.Err() != nil || invalid.modal != modalConnect || invalid.connectError == "" {
		t.Fatal("an invalid candidate changed the live connection or left the picker")
	}
	proposed, cmd = invalid.connectTo(m.cfg.URL)
	same := proposed.(Model)
	if cmd != nil || same.native != m.native || same.ctx.Err() != nil || same.modal != modalNone {
		t.Fatal("selecting the current endpoint restarted its connection")
	}
}

func TestNativeReconnectTimerBelongsToTheOriginalEndpoint(t *testing.T) {
	original := NewV2(Config{URL: "http://first.test", NoDiscover: true})
	timer := nativeReconnectMsg{client: original.native}
	current, _, err := original.bindNativeURL("http://second.test")
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	current.conn = Reconnecting
	if _, cmd := current.Update(timer); cmd != nil {
		t.Fatal("an old endpoint's reconnect timer opened a new stream")
	}
	if _, cmd := current.Update(nativeReconnectMsg{client: current.native}); cmd == nil {
		t.Fatal("the current endpoint's reconnect timer did not open a stream")
	}
}

func TestNativePreferencesPreserveTheVerifiedEndpointDuringAttach(t *testing.T) {
	config := t.TempDir()
	t.Setenv("HOME", config)
	t.Setenv("XDG_CONFIG_HOME", config)
	saveKV(kvData{ServerURL: "http://verified.test"})
	m := NewV2(Config{URL: "http://candidate.test", NoDiscover: true}).Restore()
	defer m.Close()
	m.persist()
	if got := loadKV().ServerURL; got != "http://verified.test" {
		t.Fatalf("unverified endpoint overwrote the saved pin: %q", got)
	}
}

func TestNativeFirstRunSchedulesDiscovery(t *testing.T) {
	config := t.TempDir()
	t.Setenv("HOME", config)
	t.Setenv("XDG_CONFIG_HOME", config)
	m := NewV2(Config{NoAnim: true}).Restore()
	defer m.Close()
	if m.modal != modalConnect || m.discoverCtx == nil || m.Init() == nil {
		t.Fatal("first run did not schedule the browser")
	}
}
