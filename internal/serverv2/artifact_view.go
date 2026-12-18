package serverv2

import (
	"database/sql"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/media"
)

func (routes *artifactRoutes) view(w http.ResponseWriter, r *http.Request) {
	key, ok := artifactIDPath(w, r)
	if !ok {
		return
	}
	scope, ok := routes.scope(w, r, nil, key)
	if !ok {
		return
	}
	base := artifactPathPrefix + "/" + url.PathEscape(key) + "/view"
	if r.URL.EscapedPath() == base {
		var exists int
		err := routes.db.QueryRowContext(r.Context(), "SELECT 1 FROM artifact_v2 WHERE id = ? AND project_id = ?",
			key, scope.projectID).Scan(&exists)
		if writeArtifactReadResult(w, r, key, err) {
			target := base + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			w.Header().Set("Location", target)
			w.WriteHeader(http.StatusPermanentRedirect)
		}
		return
	}
	requested := chi.URLParam(r, "*")
	if decoded, err := url.PathUnescape(requested); err == nil {
		requested = decoded
	}
	if artifactTrim(requested) != "" {
		var reason string
		requested, reason = artifactPath(requested)
		if reason != "" {
			writeArtifactInvalid(w, "files", reason)
			return
		}
	} else {
		requested = ""
	}
	var filename, provider string
	var content sql.NullString
	err := routes.db.QueryRowContext(r.Context(), `
		SELECT json_extract(info, '$.provider'), COALESCE(NULLIF(?3, ''), json_extract(info, '$.entry')),
			(SELECT value FROM json_each(files) WHERE key = COALESCE(NULLIF(?3, ''), json_extract(info, '$.entry')))
		FROM artifact_v2 WHERE id = ?1 AND project_id = ?2`, key, scope.projectID, requested).Scan(&provider, &filename, &content)
	if !writeArtifactReadResult(w, r, key, err) {
		return
	}
	if provider != "local" {
		writeArtifactInvalid(w, "artifactID", "Artifact "+key+" is hosted by provider "+quoteJSONString(provider)+", not the local server")
		return
	}
	if !content.Valid {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"_tag": "FileNotFoundError", "path": filename, "message": "Artifact file not found: " + filename,
		})
		return
	}
	headers := w.Header()
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Cache-Control", "private, no-cache")
	headers.Set("Content-Security-Policy", "sandbox allow-scripts")
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("Content-Type", artifactMIME(filename, content.String))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, content.String)
	}
}

func artifactMIME(filename, content string) string {
	ext := strings.ToLower(path.Ext(filename))
	typ := mime.TypeByExtension(ext)
	switch ext {
	case ".js", ".mjs":
		typ = "text/javascript"
	case ".md", ".markdown":
		typ = "text/markdown"
	}
	if typ != "" {
		base, _, err := mime.ParseMediaType(typ)
		if err == nil {
			if strings.HasPrefix(base, "text/") || base == "application/javascript" || base == "application/json" {
				return base + "; charset=utf-8"
			}
			return base
		}
	}
	if detected := media.DetectType([]byte(content[:min(1024, len(content))])); detected != "" {
		return detected
	}
	controls := 0
	for index := range len(content) {
		value := content[index]
		if value == 0 {
			return "application/octet-stream"
		}
		if value < 9 || (value > 13 && value < 32) {
			controls++
		}
	}
	if float64(controls) > 0.3*float64(len(content)) {
		return "application/octet-stream"
	}
	return "text/plain"
}
