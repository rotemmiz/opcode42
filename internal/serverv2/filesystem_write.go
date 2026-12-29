package serverv2

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
)

type filesystemWriteResult struct {
	Path string `json:"path"`
}

func (routes filesystemRoutes) write(w http.ResponseWriter, r *http.Request) {
	if !validLocationQuery(w, r) {
		return
	}
	path, reason := queryString(r.URL.RawQuery, "path")
	if reason == "" && path == nil {
		reason = "Missing key"
	}
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "path", reason))
		return
	}
	if !acceptBodyType(w, r, "application/octet-stream") {
		return
	}
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	// Finish receiving the body before touching the destination, including when
	// the destination already exists and the client disconnects mid-upload.
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, invalidSessionPayload("", "Unable to read the request body"))
		return
	}
	target := resolveLocationPath(directory, *path)
	if err := os.MkdirAll(filepath.Dir(target), 0o777); err != nil {
		writeUnexpected(w, r, err)
		return
	}
	if err := os.WriteFile(target, data, 0o666); err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Location sessionLocation       `json:"location"`
		Data     filesystemWriteResult `json:"data"`
	}{location, filesystemWriteResult{Path: target}})
}
