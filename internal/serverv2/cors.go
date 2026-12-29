package serverv2

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
)

var openCodeCORSOrigin = regexp.MustCompile(`^https://([a-z0-9-]+\.)*opencode\.ai$`)

// withCORS wraps the request-site policy, authorization, and routing so that
// preflight needs no credentials and every response carries the origin variance.
func withCORS(next http.Handler, configured []string) http.Handler {
	configured = slices.Clone(configured)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := w.Header()
		if origin, present := combinedHeaderValue(r.Header, "Origin"); present && isAllowedCORSOrigin(origin, configured) {
			headers.Set("Access-Control-Allow-Origin", origin)
		}
		if r.Method != http.MethodOptions {
			headers.Add("Vary", "Origin")
			next.ServeHTTP(w, r)
			return
		}

		requestedHeaders, _ := combinedHeaderValue(r.Header, "Access-Control-Request-Headers")
		vary := "Origin"
		if requestedHeaders != "" {
			vary += ", Access-Control-Request-Headers"
		}
		headers.Add("Vary", vary)
		headers.Set("Access-Control-Allow-Methods", "GET, HEAD, PUT, PATCH, POST, DELETE")
		headers.Set("Access-Control-Max-Age", "86400")
		headers.Set("Access-Control-Allow-Headers", requestedHeaders)
		w.WriteHeader(http.StatusNoContent)
	})
}

func isAllowedCORSOrigin(origin string, configured []string) bool {
	switch origin {
	case "", "tauri://localhost", "http://tauri.localhost", "https://tauri.localhost":
		return true
	}
	return strings.HasPrefix(origin, "http://localhost:") ||
		strings.HasPrefix(origin, "http://127.0.0.1:") ||
		strings.HasPrefix(origin, "oc://renderer") ||
		openCodeCORSOrigin.MatchString(origin) ||
		slices.Contains(configured, origin)
}

// combinedHeaderValue matches Fetch's header values, including the distinction
// between a missing header and a present header with an empty value.
func combinedHeaderValue(headers http.Header, name string) (string, bool) {
	values := headers.Values(name)
	switch len(values) {
	case 0:
		return "", false
	case 1:
		return strings.Trim(values[0], " \t"), true
	}
	trimmed := make([]string, len(values))
	for i, value := range values {
		trimmed[i] = strings.Trim(value, " \t")
	}
	return strings.Join(trimmed, ", "), true
}
