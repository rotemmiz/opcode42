package serverv2

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rotemmiz/opcode42/internal/auth"
)

func TestRequestSitePolicy(t *testing.T) {
	const host = "daemon.example.invalid"
	const disallowed = "https://browser.example.invalid"
	const allowed = "http://localhost:5173"
	const configured = "https://app.example.invalid"
	const errorBody = `{"_tag":"ForbiddenError","message":"Cross-site requests to the API are not allowed"}`
	configuredOrigins := []string{configured}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := withCORS(withRequestSite(next, configuredOrigins), configuredOrigins)
	for _, tc := range []struct {
		name, path, site, mode, origin, wantAllow string
		rejected                                  bool
	}{
		{"native", "/api/event", "", "", disallowed, "", false},
		{"typed navigation", "/api/event", "none", "navigate", disallowed, "", false},
		{"same-origin navigation", "/api/event", "same-origin", "navigate", disallowed, "", false},
		{"cross-site navigation", "/api/event", "cross-site", "navigate", "", "", true},
		{"same-site navigation with allowed origin", "/api/event", "same-site", "navigate", allowed, allowed, true},
		{"cross-site allowed CORS", "/api/event", "cross-site", "cors", allowed, allowed, false},
		{"same-site configured CORS", "/api/event", "same-site", "cors", configured, configured, false},
		{"same-site disallowed CORS", "/api/event", "same-site", "cors", disallowed, "", true},
		{"cross-site CORS without origin", "/api/event", "cross-site", "cors", "", "", false},
		{"cross-site CORS with opaque origin", "/api/event", "cross-site", "cors", "null", "", true},
		{"same host after URL normalization", "/api/event", "cross-site", "cors", "https://DAEMON.EXAMPLE.INVALID:443", "", false},
		{"same hostname different port", "/api/event", "cross-site", "cors", "https://" + host + ":444", "", true},
		{"same host navigation", "/api/event", "cross-site", "navigate", "https://" + host, "", true},
		{"non-API navigation", "/", "cross-site", "navigate", disallowed, "", false},
		{"non-API path prefix", "/apiary", "cross-site", "navigate", disallowed, "", false},
		{"API root", "/API;ignored/path", "cross-site", "navigate", disallowed, "", true},
		{"decoded case and repeated slashes", "//%41pI///event?dir=ignored", "cross-site", "navigate", disallowed, "", true},
		{"encoded slash", "/api%2Fevent", "cross-site", "navigate", disallowed, "", false},
		{"encoded semicolon", "/api%3Bevent", "cross-site", "navigate", disallowed, "", false},
		{"artifact view navigation", "/api/experimental/artifacts/abc/view", "cross-site", "navigate", "null", "", false},
		{"artifact view subresource", "/API//experimental/artifacts/abc/%76iew/assets", "cross-site", "cors", "null", "", false},
		{"artifact view prefix", "/api/experimental/artifacts/abc/views", "cross-site", "cors", "null", "", true},
		{"artifact view missing ID", "/api/experimental/artifacts//view", "cross-site", "cors", "null", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = host
			if tc.site != "" {
				req.Header.Set("Sec-Fetch-Site", tc.site)
			}
			if tc.mode != "" {
				req.Header.Set("Sec-Fetch-Mode", tc.mode)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if tc.rejected {
				if response.Code != http.StatusForbidden || response.Body.String() != errorBody || response.Header().Get("Content-Type") != "application/json" {
					t.Errorf("status = %d, body = %q, headers = %v", response.Code, response.Body.String(), response.Header())
				}
			} else if response.Code != http.StatusOK {
				t.Errorf("status = %d, want 200", response.Code)
			}
			if response.Header().Get("Access-Control-Allow-Origin") != tc.wantAllow || response.Header().Get("Vary") != "Origin" {
				t.Errorf("allow origin = %q, want %q, Vary = %q", response.Header().Get("Access-Control-Allow-Origin"), tc.wantAllow, response.Header().Get("Vary"))
			}
		})
	}
}

func TestRequestSiteMiddlewareOrder(t *testing.T) {
	handler := withCORS(withRequestSite(authorize(auth.Config{Username: "opencode", Password: "fixture"}, http.NotFoundHandler()), nil), nil)
	for _, tc := range []struct {
		method string
		status int
	}{
		{http.MethodGet, http.StatusForbidden},
		{http.MethodOptions, http.StatusNoContent},
	} {
		req := httptest.NewRequest(tc.method, "/api/unknown", nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != tc.status || response.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("%s: status = %d, headers = %v", tc.method, response.Code, response.Header())
		}
	}
}

func TestRequestSitePath(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"https://daemon.example.invalid/%61pi//Stuff?query=/both", "/api/stuff"},
		{"/api#excluded/path", "/api"},
		{"/ap%C4%B0", "/api\u0307"},
		{"/%61pi/%F0%9F%8C%8D", "/api/🌍"},
		{"/%61pi/%3B%23%2F%253F", "/api/%3b%23%2f%3f"},
		{"/%61pi//%E0%A4%A", "/%61pi/%e0%a4%a"},
		{"/%61pi/%FF", "/%61pi/%ff"},
	} {
		if got := requestSitePath(tc.raw); got != tc.want {
			t.Errorf("normalize %q = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
