package serverv2

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/rotemmiz/opcode42/internal/auth"
)

func TestCORSOrigin(t *testing.T) {
	const local = "http://localhost:5173"
	const denied = "https://denied.example.invalid"
	const configured = "https://configured.example.invalid"
	const second = "https://second.example.invalid"
	handler := withCORS(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), []string{configured, second})

	for _, tc := range []struct {
		name    string
		origins []string
		allowed []string
	}{
		{"absent", nil, nil},
		{"empty", []string{""}, []string{""}},
		{"null", []string{"null"}, nil},
		{"localhost port", []string{local}, []string{local}},
		{"localhost nonnumeric port", []string{"http://localhost:abc"}, []string{"http://localhost:abc"}},
		{"localhost without port", []string{"http://localhost"}, nil},
		{"case sensitive", []string{"http://LOCALHOST:5173"}, nil},
		{"IPv4 loopback", []string{"http://127.0.0.1:5173"}, []string{"http://127.0.0.1:5173"}},
		{"IPv6 loopback", []string{"http://[::1]:5173"}, nil},
		{"renderer prefix", []string{"oc://renderer.fixture.invalid"}, []string{"oc://renderer.fixture.invalid"}},
		{"tauri app", []string{"tauri://localhost"}, []string{"tauri://localhost"}},
		{"tauri HTTP", []string{"http://tauri.localhost"}, []string{"http://tauri.localhost"}},
		{"tauri HTTPS", []string{"https://tauri.localhost"}, []string{"https://tauri.localhost"}},
		{"tauri trailing slash", []string{"https://tauri.localhost/"}, nil},
		{"OpenCode domain", []string{"https://opencode.ai"}, []string{"https://opencode.ai"}},
		{"OpenCode subdomain", []string{"https://sub-1.app.opencode.ai"}, []string{"https://sub-1.app.opencode.ai"}},
		{"OpenCode uppercase", []string{"https://App.opencode.ai"}, nil},
		{"OpenCode port", []string{"https://opencode.ai:443"}, nil},
		{"OpenCode suffixed domain", []string{"https://opencode.ai.invalid"}, nil},
		{"first configured", []string{configured}, []string{configured}},
		{"second configured", []string{second}, []string{second}},
		{"configured exact match", []string{configured + "/"}, nil},
		{"repeated prefix matches", []string{local, denied}, []string{local + ", " + denied}},
		{"repeated prefix order matters", []string{denied, local}, nil},
		{"repeated exact origins", []string{configured, configured}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/info", nil)
			for _, origin := range tc.origins {
				req.Header.Add("Origin", origin)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if got := response.Header().Values("Access-Control-Allow-Origin"); !slices.Equal(got, tc.allowed) {
				t.Errorf("allow origin = %q, want %q", got, tc.allowed)
			}
			if response.Code != http.StatusOK || response.Header().Get("Vary") != "Origin" {
				t.Errorf("status = %d, headers = %v", response.Code, response.Header())
			}
			for _, name := range []string{"Access-Control-Allow-Credentials", "Access-Control-Expose-Headers", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers", "Access-Control-Max-Age"} {
				if values := response.Header().Values(name); len(values) != 0 {
					t.Errorf("unexpected %s: %q", name, values)
				}
			}
		})
	}
}

func TestCORSPreflightBypassesAuthorization(t *testing.T) {
	handler := withCORS(authorize(auth.Config{Username: "opencode", Password: "fixture"}, http.NotFoundHandler()), nil)
	for _, tc := range []struct {
		name      string
		origin    []string
		requested []string
		allow     []string
		reflected string
		vary      string
	}{
		{"bare request", nil, nil, nil, "", "Origin"},
		{"empty origin and headers", []string{""}, []string{""}, []string{""}, "", "Origin"},
		{"disallowed origin", []string{"null"}, []string{"Authorization"}, nil, "Authorization", "Origin, Access-Control-Request-Headers"},
		{"whitespace and duplicate names", []string{"http://localhost:5173"}, []string{" \tX-One, x-two , X-One \t"}, []string{"http://localhost:5173"}, "X-One, x-two , X-One", "Origin, Access-Control-Request-Headers"},
		{"repeated header lines", nil, []string{" \tX-One ", "x-two , X-One \t"}, nil, "X-One, x-two , X-One", "Origin, Access-Control-Request-Headers"},
		{"repeated empty lines", nil, []string{"", ""}, nil, ", ", "Origin, Access-Control-Request-Headers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodOptions, "/api/unknown", nil)
			if tc.name != "bare request" {
				req.Header.Set("Access-Control-Request-Method", http.MethodTrace)
				req.Header.Set("Sec-Fetch-Site", "cross-site")
				req.Header.Set("Sec-Fetch-Mode", "navigate")
			}
			for _, origin := range tc.origin {
				req.Header.Add("Origin", origin)
			}
			for _, value := range tc.requested {
				req.Header.Add("Access-Control-Request-Headers", value)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
				t.Fatalf("status = %d, body = %q", response.Code, response.Body.String())
			}
			for name, want := range map[string][]string{
				"Access-Control-Allow-Origin":  tc.allow,
				"Access-Control-Allow-Methods": {"GET, HEAD, PUT, PATCH, POST, DELETE"},
				"Access-Control-Max-Age":       {"86400"},
				"Access-Control-Allow-Headers": {tc.reflected},
				"Vary":                         {tc.vary},
				"WWW-Authenticate":             nil,
			} {
				if got := response.Header().Values(name); !slices.Equal(got, want) {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

func TestCORSWrapsAuthErrorsAndStreaming(t *testing.T) {
	const origin = "oc://renderer"
	stream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
	})
	handler := withCORS(authorize(auth.Config{Username: "opencode", Password: "fixture"}, stream), nil)
	for _, authenticated := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/api/event", nil)
		req.Header.Set("Origin", origin)
		want := http.StatusUnauthorized
		if authenticated {
			req.SetBasicAuth("opencode", "fixture")
			want = http.StatusOK
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != want || response.Flushed != authenticated {
			t.Errorf("authenticated = %t, status = %d, flushed = %t", authenticated, response.Code, response.Flushed)
		}
		if response.Header().Get("Vary") != "Origin" || response.Header().Get("Access-Control-Allow-Origin") != origin {
			t.Errorf("authenticated = %t, headers = %v", authenticated, response.Header())
		}
	}
}
