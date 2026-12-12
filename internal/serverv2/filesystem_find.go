package serverv2

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

func (routes filesystemRoutes) find(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.RawQuery
	query, reason := queryString(raw, "query")
	if reason == "" && query == nil {
		reason = "Missing key"
	}
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "query", reason))
		return
	}
	kind, reason := queryString(raw, "type")
	if reason != "" || (kind != nil && *kind != "file" && *kind != "directory") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "type", `Expected "file" | "directory"`))
		return
	}
	value, reason := queryString(raw, "limit")
	limit := 50
	if reason == "" && value != nil {
		limit, reason = sessionLimit(*value)
	}
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "limit", reason))
		return
	}
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	if resolved, err := filepath.EvalSymlinks(directory); err == nil {
		directory = resolved
	}
	entries, err := findWorkspaceEntries(r.Context(), directory, strings.TrimSpace(*query), kind, limit)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, filesystemEntries{Location: location, Data: entries})
}

func findWorkspaceEntries(ctx context.Context, directory, query string, kind *string, limit int) ([]filesystemEntry, error) {
	type match struct {
		filesystemEntry
		score int
	}
	// Git's ignore rules apply in linked checkouts too. Non-Git locations
	// expose directories that contain searchable files.
	gitRoot := vcsGitWorktree(ctx, directory) != ""
	fileDirectories := map[string]bool{}
	var matches []match
	query = strings.ToLower(query)
	err := filepath.WalkDir(directory, func(absolute string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		relative, err := filepath.Rel(directory, absolute)
		if err != nil {
			return err
		}
		item := filesystemEntry{Path: filepath.ToSlash(relative), Type: "file"}
		switch {
		case entry.IsDir():
			item.Type = "directory"
			if relative == "." {
				item.Path = ""
			}
			item.Path += "/"
		case !entry.Type().IsRegular():
			return nil
		default:
			if !gitRoot {
				for parent := path.Dir(item.Path); parent != "." && !fileDirectories[parent+"/"]; parent = path.Dir(parent) {
					fileDirectories[parent+"/"] = true
				}
			}
		}
		if kind != nil && item.Type != *kind {
			return nil
		}
		if score, ok := scoreWorkspacePath(query, item.Path); ok {
			matches = append(matches, match{item, score})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if gitRoot {
		paths := make([]string, 0, len(matches))
		for _, item := range matches {
			if item.Path != "/" {
				paths = append(paths, item.Path)
			}
		}
		ignored := ignoredWorkspacePaths(ctx, directory, paths)
		matches = slices.DeleteFunc(matches, func(item match) bool { return ignored[item.Path] })
	} else {
		matches = slices.DeleteFunc(matches, func(item match) bool { return item.Type == "directory" && !fileDirectories[item.Path] })
	}
	slices.SortStableFunc(matches, func(a, b match) int {
		if order := cmp.Compare(b.score, a.score); order != 0 {
			return order
		}
		if query != "" {
			if order := cmp.Compare(len(a.Path), len(b.Path)); order != 0 {
				return order
			}
		}
		return strings.Compare(a.Path, b.Path)
	})
	result := make([]filesystemEntry, 0, min(limit, len(matches)))
	for _, item := range matches[:min(limit, len(matches))] {
		result = append(result, item.filesystemEntry)
	}
	return result, nil
}

func ignoredWorkspacePaths(ctx context.Context, directory string, paths []string) map[string]bool {
	if len(paths) == 0 {
		return nil
	}
	cmd := locationGitCommand(ctx, directory, vcsGitArguments("check-ignore", "--stdin", "-z")...)
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00") + "\x00")
	output, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return nil
	}
	ignored := make(map[string]bool)
	for item := range strings.SplitSeq(string(output), "\x00") {
		ignored[item] = true
	}
	return ignored
}

// Prefer contiguous filename matches, then contiguous path matches, then
// subsequences. Some callers use abbreviations spanning path segments.
func scoreWorkspacePath(query, item string) (int, bool) {
	if query == "" {
		return 0, true
	}
	item = strings.ToLower(strings.TrimSuffix(item, "/"))
	base := path.Base(item)
	switch {
	case strings.HasPrefix(base, query):
		return 3, true
	case strings.Contains(base, query):
		return 2, true
	case strings.Contains(item, query):
		return 1, true
	}
	for _, char := range query {
		index := strings.IndexRune(item, char)
		if index < 0 {
			return 0, false
		}
		_, width := utf8.DecodeRuneInString(item[index:])
		item = item[index+width:]
	}
	return 0, true
}
