package serverv2

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	whatwgurl "github.com/nlnwa/whatwg-url/url"
)

const workspaceReadPrefix = "/api/fs/read/"

func (routes filesystemRoutes) read(w http.ResponseWriter, r *http.Request) {
	escaped := r.URL.EscapedPath()
	if escaped == strings.TrimSuffix(workspaceReadPrefix, "/") {
		notFound(w, r)
		return
	}
	_, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	parsed, err := whatwgurl.Parse("http://localhost" + escaped)
	if err != nil {
		notFound(w, r)
		return
	}
	path := parsed.Pathname()
	raw := path[min(len(path), len(workspaceReadPrefix)):]
	requested, err := url.PathUnescape(raw)
	if err != nil || !utf8.ValidString(requested) {
		writeWorkspaceFileNotFound(w, raw, "File")
		return
	}
	if !strings.HasPrefix(path, workspaceReadPrefix) {
		writeWorkspaceFileNotFound(w, requested, "File")
		return
	}
	file, target, err := openConfinedWorkspaceFile(directory, requested)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			writeWorkspaceFileNotFound(w, requested, "File")
		} else {
			writeUnexpected(w, r, err)
		}
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if !info.Mode().IsRegular() {
		writeWorkspaceFileNotFound(w, requested, "File")
		return
	}
	serveWorkspaceFile(w, r, file, info, requested, target)
}

func openConfinedWorkspaceFile(directory, requested string) (*os.File, string, error) {
	target := resolveLocationPath(directory, requested)
	if _, ok := containedWorkspacePath(directory, target); !ok || strings.ContainsRune(requested, 0) {
		return nil, "", os.ErrNotExist
	}
	rootPath, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, "", err
	}
	target, err = filepath.EvalSymlinks(target)
	if err != nil {
		return nil, "", err
	}
	name, ok := containedWorkspacePath(rootPath, target)
	if !ok {
		return nil, "", os.ErrNotExist
	}
	// An in-scope absolute symlink is allowed. Open its resolved target through
	// the directory descriptor so a later symlink replacement cannot escape.
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = root.Close() }()
	file, err := openWorkspaceFile(root, name)
	return file, target, err
}

func containedWorkspacePath(root, target string) (string, bool) {
	relative, err := filepath.Rel(root, target)
	return relative, err == nil && filepath.IsLocal(relative)
}

var workspaceRangePattern = regexp.MustCompile(`(?i)^bytes=\s*([0-9]*)\s*-\s*([0-9]*)\s*$`)

func parseWorkspaceRange(value string, size int64) (offset, length int64, status int) {
	match := workspaceRangePattern.FindStringSubmatch(strings.TrimSpace(value))
	if match == nil || (match[1] == "" && match[2] == "") {
		return 0, size, http.StatusOK
	}
	if match[1] == "" {
		length, _ := strconv.ParseInt(match[2], 10, 64)
		if length == 0 || size == 0 {
			return 0, 0, http.StatusRequestedRangeNotSatisfiable
		}
		length = min(length, size)
		return size - length, length, http.StatusPartialContent
	}
	offset, _ = strconv.ParseInt(match[1], 10, 64)
	end := size - 1
	if match[2] != "" {
		end, _ = strconv.ParseInt(match[2], 10, 64)
	}
	if offset >= size || offset > end {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	return offset, min(end, size-1) - offset + 1, http.StatusPartialContent
}

func serveWorkspaceFile(w http.ResponseWriter, r *http.Request, file *os.File, info os.FileInfo, requested, target string) {
	modified := info.ModTime().UTC().Truncate(time.Second)
	stamp := max(0, info.ModTime().UnixMilli())
	if stamp == 0 {
		modified = time.Time{}
	}
	etag := fmt.Sprintf(`W/"%x-%x"`, info.Size(), stamp)
	if workspaceFileNotModified(r, etag, modified) {
		workspaceFileHeaders(w.Header(), etag, modified, requested, target)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	offset, length, status := int64(0), info.Size(), http.StatusOK
	if r.Method == http.MethodGet && workspaceIfRangeMatches(r.Header.Get("If-Range"), etag, modified) {
		offset, length, status = parseWorkspaceRange(r.Header.Get("Range"), info.Size())
	}
	headers := w.Header()
	headers.Set("Accept-Ranges", "bytes")
	if status == http.StatusRequestedRangeNotSatisfiable {
		headers.Set("Cache-Control", "private, no-store")
		headers.Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size()))
		w.WriteHeader(status)
		return
	}
	workspaceFileHeaders(headers, etag, modified, requested, target)
	headers.Set("Content-Length", strconv.FormatInt(length, 10))
	if status == http.StatusPartialContent {
		headers.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, info.Size()))
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, io.NewSectionReader(file, offset, length))
	}
}

func stripWeakWorkspaceETag(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(strings.ToLower(value), "w/") {
		return value[2:]
	}
	return value
}

func workspaceFileNotModified(r *http.Request, etag string, modified time.Time) bool {
	if tags := r.Header.Values("If-None-Match"); len(tags) != 0 {
		for tag := range strings.SplitSeq(strings.Join(tags, ","), ",") {
			if strings.TrimSpace(tag) == "*" || stripWeakWorkspaceETag(tag) == stripWeakWorkspaceETag(etag) {
				return true
			}
		}
		return false
	}
	since, err := http.ParseTime(r.Header.Get("If-Modified-Since"))
	return !modified.IsZero() && err == nil && !modified.After(since)
}

func workspaceIfRangeMatches(value, etag string, modified time.Time) bool {
	if value == "" {
		return true
	}
	if stripped := stripWeakWorkspaceETag(value); strings.HasPrefix(stripped, `"`) {
		return stripped == stripWeakWorkspaceETag(etag)
	}
	when, err := http.ParseTime(value)
	return !modified.IsZero() && err == nil && when.Equal(modified)
}

func workspaceFileHeaders(headers http.Header, etag string, modified time.Time, requested, target string) {
	headers.Set("Cache-Control", "private, no-cache, no-transform")
	headers.Set("ETag", etag)
	if !modified.IsZero() {
		headers.Set("Last-Modified", modified.Format(http.TimeFormat))
	}
	headers.Set("Content-Type", workspaceFileType(target))
	headers.Set("Content-Disposition", workspaceFileDisposition(filepath.Base(requested)))
	headers.Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; media-src 'self'; sandbox")
	headers.Set("Referrer-Policy", "no-referrer")
	headers.Set("X-Content-Type-Options", "nosniff")
}

func workspaceFileType(path string) string {
	value := mime.TypeByExtension(filepath.Ext(path))
	if value == "" {
		return "application/octet-stream"
	}
	media, _, err := mime.ParseMediaType(value)
	if err != nil {
		return "application/octet-stream"
	}
	if media == "text/html" || media == "text/javascript" || media == "application/javascript" || media == "application/x-javascript" || strings.HasSuffix(media, "/xml") || strings.HasSuffix(media, "+xml") {
		return "text/plain; charset=utf-8"
	}
	return media
}

func workspaceFileDisposition(name string) string {
	var fallback strings.Builder
	for _, char := range name {
		switch {
		case char > 0xffff:
			fallback.WriteString("__")
		case char < 0x20 || char > 0x7e || strings.ContainsRune(`"\%`, char):
			fallback.WriteByte('_')
		default:
			fallback.WriteRune(char)
		}
	}
	encoded := strings.NewReplacer("+", "%20", "%21", "!").Replace(url.QueryEscape(name))
	return `attachment; filename="` + fallback.String() + `"; filename*=UTF-8''` + encoded
}
