package serverv2

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strings"
)

const webScriptSources = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'"
const webResourceSources = "; style-src 'self' 'unsafe-inline'; img-src 'self' data: https: blob:; font-src 'self' data:; media-src 'self' data: blob:; connect-src * data: blob:; worker-src 'self' blob:; frame-src 'self' blob:; object-src 'self' blob:"

var themePreloadScript = regexp.MustCompile(`(?is)<script\b[^>]*\bid=["']oc-theme-preload-script["'][^>]*>(.*?)</script>`)

// withWebUI serves the installed app before authorization so it can show sign-in.
func withWebUI(assets fs.FS, api http.Handler) http.Handler {
	if assets == nil {
		return api
	}
	index, _ := fs.ReadFile(assets, "index.html")
	indexCSP := webScriptSources + webResourceSources
	if script := themePreloadScript.FindSubmatch(index); script != nil {
		hash := sha256.Sum256(script[1])
		indexCSP = webScriptSources + " 'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'" + webResourceSources
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathname := r.URL.EscapedPath()
		if pathname == "/api" || pathname == "/openapi.json" || strings.HasPrefix(pathname, "/api/") ||
			strings.HasPrefix(pathname, "/auth/") || strings.HasPrefix(pathname, "//") {
			api.ServeHTTP(w, r)
			return
		}
		name := strings.TrimPrefix(pathname, "/")
		var body io.Reader
		if name != "index.html" {
			file, err := assets.Open(name)
			if err == nil {
				defer func() { _ = file.Close() }()
				if info, err := file.Stat(); err == nil && info.Mode().IsRegular() {
					body = file
				}
			}
		}
		if body == nil {
			if strings.HasPrefix(name, "_assets/") || strings.HasPrefix(name, "icons/") {
				w.Header().Set("Cache-Control", "no-store")
				notFound(w, r)
				return
			}
			if index == nil {
				notFound(w, r)
				return
			}
			name, body = "index.html", bytes.NewReader(index)
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		media := mime.TypeByExtension(path.Ext(name))
		if media == "" {
			media = "application/octet-stream"
		}
		cache, policy := "public, max-age=31536000, immutable", webScriptSources+webResourceSources
		switch name {
		case "index.html":
			cache, policy = "no-cache", indexCSP
		case "sw.js", "registerSW.js":
			cache = "no-cache"
		}
		w.Header().Set("Content-Type", media)
		w.Header().Set("Cache-Control", cache)
		w.Header().Set("Content-Security-Policy", policy)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.Copy(w, body)
		}
	})
}
