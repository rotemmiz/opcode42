package serverv2

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type filesystemRoutes struct{ cwd string }

type filesystemEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

type filesystemEntries struct {
	Location sessionLocation   `json:"location"`
	Data     []filesystemEntry `json:"data"`
}

func nativeWorkspaceLocation(w http.ResponseWriter, r *http.Request, cwd string) (sessionLocation, string, bool) {
	directory := normalizeRequestedDirectory(requestDirectory(r, cwd))
	absolute := resolveLocationPath(cwd, directory)
	info, err := os.Stat(absolute)
	switch {
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, locationNotFound{
			Tag: "LocationNotFoundError", Location: map[string]string{"directory": directory},
			Message: "Location not found: " + directory,
		})
	case err != nil:
		writeUnexpected(w, r, err)
	case !info.IsDir():
		writeUnexpected(w, r, errors.New("location is not a directory"))
	default:
		holdLocation(r.Context(), absolute)
		return sessionLocation{Directory: directory}, absolute, true
	}
	return sessionLocation{}, "", false
}

func (routes filesystemRoutes) list(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	value, reason := queryString(r.URL.RawQuery, "path")
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "path", reason))
		return
	}
	requested := "."
	if value != nil {
		requested = *value
	}
	target := resolveLocationPath(directory, requested)
	entries, err := os.ReadDir(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			writeWorkspaceFileNotFound(w, requested, "Directory")
		} else {
			writeUnexpected(w, r, err)
		}
		return
	}
	result := make([]filesystemEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() && !entry.IsDir() {
			continue
		}
		relative, err := filepath.Rel(directory, filepath.Join(target, entry.Name()))
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		item := filesystemEntry{Path: filepath.ToSlash(relative), Type: "file"}
		if entry.IsDir() {
			item.Path += "/"
			item.Type = "directory"
		}
		result = append(result, item)
	}
	order := collate.New(language.English)
	slices.SortStableFunc(result, func(a, b filesystemEntry) int {
		if a.Type != b.Type {
			return strings.Compare(a.Type, b.Type)
		}
		return order.CompareString(a.Path, b.Path)
	})
	writeJSON(w, http.StatusOK, filesystemEntries{Location: location, Data: result})
}

func writeWorkspaceFileNotFound(w http.ResponseWriter, path, kind string) {
	writeJSON(w, http.StatusNotFound, struct {
		apiError
		Path string `json:"path"`
	}{apiError{Tag: "FileNotFoundError", Message: kind + " not found: " + path}, path})
}
