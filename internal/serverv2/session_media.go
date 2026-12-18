package serverv2

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/media"
)

func (writer sessionWriter) mediaBlob(directory string) bool {
	if writer.config == nil {
		return false
	}
	if directory == "" {
		directory = writer.cwd
	}
	scope, err := writer.config.location(directory)
	return err == nil && experimentalFlag(*scope.entries.Load(), "media_blob")
}

func (writer sessionWriter) mediaContext(ctx context.Context, directory string) context.Context {
	if writer.mediaBlob(directory) {
		return media.WithSessionExternalization(ctx)
	}
	return ctx
}

func (writer sessionWriter) mediaRefs(r *http.Request, sessionID string) bool {
	for _, value := range r.Header.Values("X-OpenCode-Capabilities") {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "experimental-media-uri") {
				row, err := writer.sessions.GetV2(r.Context(), sessionID)
				return err == nil && writer.mediaBlob(row.Directory)
			}
		}
	}
	return false
}

func (writer sessionWriter) mediaContent(w http.ResponseWriter, r *http.Request) {
	hash, err := url.PathUnescape(chi.URLParam(r, "hash"))
	if err != nil || !media.ValidSessionHash(hash) {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "hash", "Expected a string matching the RegExp "+media.SessionHashPattern))
		return
	}
	etag := `"` + hash + `"`
	notModified := matchesETag(r.Header.Values("If-None-Match"), etag)
	blob, err := writer.sessions.ReadMediaV2(r.Context(), hash, !notModified)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"_tag": "FileNotFoundError", "path": "/api/experimental/media/" + hash, "message": "Media blob not found: " + hash,
		})
		return
	}
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}

	mime := "application/octet-stream"
	switch blob.MIME {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		mime = blob.MIME
	}
	headers := w.Header()
	setDownloadHeaders(headers, mime, "attachment")
	headers.Set("ETag", etag)
	headers.Set("Cache-Control", "private, max-age=31536000, immutable")
	if notModified {
		headers.Del("Content-Type")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	headers.Set("Content-Length", strconv.Itoa(len(blob.Data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(blob.Data)
	}
}
