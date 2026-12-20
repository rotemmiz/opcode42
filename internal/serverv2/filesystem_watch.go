package serverv2

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
)

func (routes filesystemRoutes) watch(w http.ResponseWriter, r *http.Request) {
	location, directory, path, ok := routes.fileWatchRequest(w, r)
	if !ok {
		return
	}
	file, _, err := openConfinedWorkspaceFile(directory, path)
	if err == nil {
		info, statErr := file.Stat()
		_ = file.Close()
		switch {
		case statErr != nil:
			err = statErr
		case !info.Mode().IsRegular():
			err = os.ErrNotExist
		}
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			writeWorkspaceFileNotFound(w, path, "File")
		} else {
			writeUnexpected(w, r, err)
		}
		return
	}
	target := resolveLocationPath(directory, path)
	parent, err := confinedWatchParent(directory, target)
	if err != nil {
		writeWorkspaceFileNotFound(w, path, "File")
		return
	}
	if err := routes.watches.add(location.Directory, target, parent); err != nil {
		slog.WarnContext(r.Context(), "watch V2 file", "path", target, "error", err)
		writeServiceUnavailable(w, "filewatcher", "File watching is not available for this location")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (routes filesystemRoutes) unwatch(w http.ResponseWriter, r *http.Request) {
	location, directory, path, ok := routes.fileWatchRequest(w, r)
	if !ok {
		return
	}
	routes.watches.remove(location.Directory, resolveLocationPath(directory, path))
	w.WriteHeader(http.StatusNoContent)
}

func (routes filesystemRoutes) fileWatchRequest(w http.ResponseWriter, r *http.Request) (sessionLocation, string, string, bool) {
	if !validLocationQuery(w, r) || !acceptJSON(w, r) {
		return sessionLocation{}, "", "", false
	}
	payload, ok := readV2Payload(w, r, "filesystemWatch")
	if !ok {
		return sessionLocation{}, "", "", false
	}
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	return location, directory, payload["path"].(string), ok
}

// Watch the directory entry the client named, including when it is an in-scope
// symlink. A parent directory watch survives unlink and atomic replacement.
func confinedWatchParent(directory, target string) (string, error) {
	root, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return "", err
	}
	if _, ok := containedWorkspacePath(root, parent); !ok {
		return "", os.ErrNotExist
	}
	return parent, nil
}
