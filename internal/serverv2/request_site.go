package serverv2

import (
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	whatwgurl "github.com/nlnwa/whatwg-url/url"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

var (
	requestSiteURLOrigin = regexp.MustCompile(`^[^/]*//[^/]*`)
	requestSiteSlashes   = regexp.MustCompile(`/{2,}`)
	artifactViewPath     = regexp.MustCompile(`^/api/experimental/artifacts/[^/]+/view(/|$)`)
)

func withRequestSite(next http.Handler, configured []string) http.Handler {
	configured = slices.Clone(configured)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rejectedRequestSite(r, configured) {
			writeJSON(w, http.StatusForbidden, apiError{
				Tag:     "ForbiddenError",
				Message: "Cross-site requests to the API are not allowed",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func rejectedRequestSite(r *http.Request, configured []string) bool {
	site, _ := combinedHeaderValue(r.Header, "Sec-Fetch-Site")
	if site != "cross-site" && site != "same-site" {
		return false
	}
	target := r.RequestURI
	if target == "" {
		target = r.URL.RequestURI()
	}
	path := requestSitePath(target)
	if path != "/api" && !strings.HasPrefix(path, "/api/") {
		return false
	}
	// Sandboxed artifact views may make requests with an opaque origin.
	if artifactViewPath.MatchString(path) {
		return false
	}
	mode, _ := combinedHeaderValue(r.Header, "Sec-Fetch-Mode")
	if mode == "navigate" {
		return true
	}
	origin, present := combinedHeaderValue(r.Header, "Origin")
	if !present || isAllowedCORSOrigin(origin, configured) {
		return false
	}
	parsed, err := whatwgurl.Parse(origin)
	return r.Host == "" || err != nil || parsed.Host() != r.Host
}

func requestSitePath(target string) string {
	if !strings.HasPrefix(target, "/") {
		target = requestSiteURLOrigin.ReplaceAllString(target, "")
	}
	if end := strings.IndexAny(target, "?;#"); end >= 0 {
		target = target[:end]
	}
	return cases.Lower(language.Und).String(requestSiteSlashes.ReplaceAllString(decodeRequestSitePath(target), "/"))
}

// decodeRequestSitePath follows JavaScript decodeURI, which preserves escaped
// URI delimiters and leaves the entire original path in use after a decode error.
func decodeRequestSitePath(path string) string {
	if !strings.Contains(path, "%") {
		return path
	}
	var decoded strings.Builder
	decoded.Grow(len(path))
	for i := 0; i < len(path); i++ {
		if path[i] != '%' {
			decoded.WriteByte(path[i])
			continue
		}
		if i+2 >= len(path) {
			return path
		}
		value, err := strconv.ParseUint(path[i+1:i+3], 16, 8)
		if err != nil {
			return path
		}
		if strings.ContainsRune("#$&+,/:;=?@", rune(value)) {
			decoded.WriteString(path[i : i+3])
		} else {
			decoded.WriteByte(byte(value))
		}
		i += 2
	}
	if !utf8.ValidString(decoded.String()) {
		return path
	}
	return decoded.String()
}
