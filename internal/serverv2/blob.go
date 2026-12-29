package serverv2

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/blob"
	"github.com/rotemmiz/opcode42/internal/session"
)

type blobRoutes struct {
	store    *blob.Store
	sessions *session.Store
}

func (routes blobRoutes) register(mux *chi.Mux) {
	const path = "/api/experimental/blob"
	const item = path + "/{blobID}"
	mux.Get(path, routes.list)
	mux.Post(path, routes.create)
	mux.Get(item, routes.get)
	mux.Patch(item, routes.update)
	mux.Delete(item, routes.remove)
	mux.Get(item+"/content", routes.content)
}

type blobScope struct {
	SessionID *string `json:"sessionID,omitempty"`
	MIME      *string `json:"mime,omitempty"`
}

type blobCursor struct {
	blobScope
	Time      int64  `json:"time"`
	ID        string `json:"id"`
	Direction string `json:"direction"`
}

func (scope blobScope) cursor(info blob.Info, direction string) *string {
	body, _ := compactJavaScriptJSON(blobCursor{scope, info.Time.Created, info.ID, direction})
	encoded := base64.RawURLEncoding.EncodeToString(body)
	return &encoded
}

func decodeBlobCursor(encoded string) (blobScope, *blob.Anchor, error) {
	fields, err := decodeCursorObject(encoded)
	if err != nil {
		return blobScope{}, nil, err
	}
	scope := blobScope{SessionID: cursorString(fields["sessionID"]), MIME: cursorString(fields["mime"])}
	if (fields["sessionID"] != nil && (scope.SessionID == nil || !validSessionID(*scope.SessionID))) ||
		(fields["mime"] != nil && scope.MIME == nil) {
		return blobScope{}, nil, errInvalidCursor
	}
	id, direction := cursorString(fields["id"]), cursorString(fields["direction"])
	var stamp *float64
	if id == nil || !blob.ValidID(*id) || direction == nil ||
		(*direction != "next" && *direction != "previous") ||
		json.Unmarshal(fields["time"], &stamp) != nil || stamp == nil {
		return blobScope{}, nil, errInvalidCursor
	}
	return scope, &blob.Anchor{ID: *id, Time: *stamp, Previous: *direction == "previous"}, nil
}

func (routes blobRoutes) list(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.RawQuery
	sessionID, invalid := blobSessionQuery(raw)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	mime, message := queryString(raw, "mime")
	if message != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "mime", message))
		return
	}
	limit := 50
	if value, message := queryString(raw, "limit"); message != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "limit", "Expected an integer"))
		return
	} else if value != nil {
		limit, message = sessionLimit(*value)
		if message != "" {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "limit", message))
			return
		}
	}
	cursor, message := queryString(raw, "cursor")
	if message != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "cursor", message))
		return
	}
	scope := blobScope{SessionID: sessionID, MIME: mime}
	var anchor *blob.Anchor
	if cursor != nil {
		var err error
		scope, anchor, err = decodeBlobCursor(*cursor)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Tag: "InvalidCursorError", Message: "Invalid cursor"})
			return
		}
	}
	rows, err := routes.store.List(r.Context(), blob.Filter{SessionID: scope.SessionID, MIME: scope.MIME, Limit: limit, After: anchor})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	page := struct {
		Data   []blob.Info `json:"data"`
		Cursor struct {
			Previous *string `json:"previous"`
			Next     *string `json:"next"`
		} `json:"cursor"`
	}{Data: rows}
	if len(rows) != 0 {
		page.Cursor.Previous = scope.cursor(rows[0], "previous")
		page.Cursor.Next = scope.cursor(rows[len(rows)-1], "next")
	}
	writeJSON(w, http.StatusOK, page)
}

func blobSessionQuery(raw string) (*string, *invalidRequestError) {
	id, message := queryString(raw, "sessionID")
	if message != "" || (id != nil && !validSessionID(*id)) {
		return nil, invalidRequest("Query", "sessionID", invalidSessionID)
	}
	return id, nil
}

func (routes blobRoutes) create(w http.ResponseWriter, r *http.Request) {
	name, message := queryString(r.URL.RawQuery, "name")
	if message != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "name", message))
		return
	}
	sessionID, invalid := blobSessionQuery(r.URL.RawQuery)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	if sessionID != nil {
		if _, err := routes.sessions.GetV2(r.Context(), *sessionID); errors.Is(err, session.ErrNotFound) {
			writeSessionNotFound(w, *sessionID)
			return
		} else if err != nil {
			writeUnexpected(w, r, err)
			return
		}
	}
	item, err := routes.store.Write(r.Context(), r.Body, blob.WriteOptions{SessionID: sessionID, Name: name, MIME: r.Header.Get("Content-Type")})
	var upload blob.UploadError
	switch {
	case err == nil:
		writeBlob(w, item)
	case errors.As(err, &upload):
		writeJSON(w, http.StatusBadRequest, apiError{Tag: "InvalidRequestError", Message: "The upload ended before its body was complete"})
	default:
		slog.ErrorContext(r.Context(), "V2 blob upload failed", "error", err)
		writeServiceUnavailable(w, "blob", "Could not store blob.")
	}
}

func blobPathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := url.PathUnescape(chi.URLParam(r, "blobID"))
	if err != nil || !utf8.ValidString(id) {
		notFound(w, r)
		return "", false
	}
	if !blob.ValidID(id) {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "blobID", "Expected a string matching the RegExp "+blob.IDPattern))
		return "", false
	}
	return id, true
}

func writeBlob(w http.ResponseWriter, item blob.Info) {
	writeJSON(w, http.StatusOK, dataResponse[blob.Info]{Data: item})
}

func writeBlobError(w http.ResponseWriter, r *http.Request, id string, err error) {
	if !errors.Is(err, blob.ErrNotFound) {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusNotFound, struct {
		apiError
		BlobID string `json:"blobID"`
	}{apiError{Tag: "BlobNotFoundError", Message: "Blob not found: " + id}, id})
}

func (routes blobRoutes) get(w http.ResponseWriter, r *http.Request) {
	id, ok := blobPathID(w, r)
	if !ok {
		return
	}
	item, err := routes.store.Get(r.Context(), id)
	if err != nil {
		writeBlobError(w, r, id, err)
		return
	}
	writeBlob(w, item)
}

func (routes blobRoutes) update(w http.ResponseWriter, r *http.Request) {
	id, ok := blobPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "blobUpdate")
	if !ok {
		return
	}
	var patch blob.Patch
	if name, ok := value["name"].(string); ok {
		patch.Name = &name
	}
	if metadata := value["metadata"]; metadata != nil {
		encoded, err := compactJavaScriptJSON(metadata)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		patch.Metadata = encoded
		if len(patch.Metadata) > blob.MetadataLimit {
			writeJSON(w, http.StatusBadRequest, struct {
				apiError
				Field string `json:"field"`
			}{apiError{Tag: "InvalidRequestError", Message: fmt.Sprintf("metadata must be at most %d bytes as JSON", blob.MetadataLimit)}, "metadata"})
			return
		}
	}
	item, err := routes.store.Update(r.Context(), id, patch)
	if err != nil {
		writeBlobError(w, r, id, err)
		return
	}
	writeBlob(w, item)
}

func (routes blobRoutes) remove(w http.ResponseWriter, r *http.Request) {
	id, ok := blobPathID(w, r)
	if !ok {
		return
	}
	if err := routes.store.Delete(r.Context(), id); err != nil {
		writeBlobError(w, r, id, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var unsafeBlobMIME = regexp.MustCompile(`(?i)^(text/html|text/javascript|application/(x-)?javascript)\b|[/+]xml\b`)

func (routes blobRoutes) content(w http.ResponseWriter, r *http.Request) {
	id, ok := blobPathID(w, r)
	if !ok {
		return
	}
	item, err := routes.store.Get(r.Context(), id)
	if err != nil {
		writeBlobError(w, r, id, err)
		return
	}
	etag := `"` + id + `"`
	offset, length, status := int64(0), item.Bytes, http.StatusOK
	if matchesETag(r.Header.Values("If-None-Match"), etag) {
		status = http.StatusNotModified
	} else if values := r.Header.Values("If-Range"); len(values) == 0 || strings.TrimSpace(strings.Join(values, ",")) == etag {
		offset, length, status = parseByteRange(strings.Join(r.Header.Values("Range"), ","), item.Bytes)
	}
	var content io.Reader
	if status == http.StatusOK || status == http.StatusPartialContent {
		file, err := routes.store.OpenContent(item)
		if err != nil {
			writeBlobError(w, r, id, err)
			return
		}
		defer func() { _ = file.Close() }()
		content = io.NewSectionReader(file, offset, length)
	}

	mime := item.MIME
	if unsafeBlobMIME.MatchString(mime) {
		mime = "text/plain; charset=utf-8"
	}
	headers := w.Header()
	setDownloadHeaders(headers, mime, "attachment")
	headers.Set("Cache-Control", "private, max-age=31536000, immutable")
	headers.Set("ETag", etag)
	headers.Set("Accept-Ranges", "bytes")
	switch status {
	case http.StatusPartialContent:
		headers.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, item.Bytes))
	case http.StatusRequestedRangeNotSatisfiable:
		headers.Set("Content-Range", fmt.Sprintf("bytes */%d", item.Bytes))
	}
	if content != nil {
		headers.Set("Content-Length", strconv.FormatInt(length, 10))
	}
	w.WriteHeader(status)
	if content != nil && r.Method != http.MethodHead {
		_, _ = io.Copy(w, content)
	}
}
