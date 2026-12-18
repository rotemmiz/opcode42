package serverv2

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	whatwgurl "github.com/nlnwa/whatwg-url/url"

	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type locationProject struct {
	ID        string `json:"id"`
	Directory string `json:"directory"`
	Canonical string `json:"canonical"`
	VCS       string `json:"-"`
}

type locationInfo struct {
	Directory string          `json:"directory"`
	Project   locationProject `json:"project"`
}

type locationNotFound struct {
	Tag      string            `json:"_tag"`
	Location map[string]string `json:"location"`
	Message  string            `json:"message"`
}

func locationHandler(cwd string, catalog *project.Catalog, events *eventFeed) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		directory := normalizeRequestedDirectory(requestDirectory(r, cwd))
		localPath := resolveLocationPath(cwd, directory)
		if !validateWorkspaceDirectory(w, r, directory, localPath) {
			return
		}
		dir, err := openLocationDirectory(localPath)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		_ = dir.Close()
		holdLocation(r.Context(), localPath)
		found := resolveLiveLocationProject(r.Context(), worktree.Resolve(localPath))
		updated, err := catalog.Discover(r.Context(), project.Discovered{
			ID: found.ID, Directory: found.Directory, Canonical: found.Canonical, VCS: found.VCS,
		})
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		if updated != nil {
			events.publishVolatile("project.updated", localPath, *updated)
		}
		writeJSON(w, http.StatusOK, locationInfo{Directory: directory, Project: found})
	}
}

func normalizeRequestedDirectory(directory string) string {
	if runtime.GOOS == "windows" && !strings.HasPrefix(directory, "/") {
		return filepath.Clean(directory)
	}
	return path.Clean(directory)
}

func requestDirectory(r *http.Request, cwd string) string {
	if directory := firstFormValue(r.URL.RawQuery, "location[directory]"); directory != "" {
		return directory
	}
	if header := r.Header.Get("X-Opencode-Directory"); header != "" {
		if decoded, err := url.PathUnescape(header); err == nil && utf8.ValidString(decoded) {
			return decoded
		}
		return header
	}
	return cwd
}

func validLocationQuery(w http.ResponseWriter, r *http.Request) bool {
	for range formValues(r.URL.RawQuery, "location") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "location", "Expected object"))
		return false
	}
	return true
}

func validateWorkspaceDirectory(w http.ResponseWriter, r *http.Request, directory, absolute string) bool {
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
		return true
	}
	return false
}

func resolveLocationProject(ctx context.Context, directory string) locationProject {
	root, provider := locationVCSRoot(directory)
	switch provider {
	case "git":
		if project, ok := gitLocationProject(ctx, root); ok {
			return project
		}
	case "hg":
		id := cachedLocationID(filepath.Join(root, ".hg"))
		if id == "" {
			if output, err := locationHgCommand(ctx, root, "log", "-r", "roots(all())", "-T", "{node}\n").Output(); err == nil {
				id = firstLocationRoot(string(output))
			}
		}
		return locationProject{ID: locationID(id, root), Directory: root, Canonical: root, VCS: provider}
	}
	return locationProject{ID: locationID("", directory), Directory: directory, Canonical: directory}
}

func locationVCSRoot(directory string) (root, provider string) {
	for current := directory; ; current = filepath.Dir(current) {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			return current, "git"
		}
		if _, err := os.Stat(filepath.Join(current, ".hg")); err == nil {
			return current, "hg"
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	return "", ""
}

func gitLocationProject(ctx context.Context, root string) (locationProject, bool) {
	metadata, _ := runLocationGit(ctx, root, "rev-parse", "--git-dir", "--git-common-dir", "--show-toplevel")
	paths := strings.Split(strings.ReplaceAll(metadata, "\r\n", "\n"), "\n")
	if len(paths) < 2 || paths[0] == "" || paths[1] == "" {
		return locationProject{}, false
	}
	gitDirectory := resolveLocationPath(root, paths[0])
	commonDirectory := resolveLocationPath(root, paths[1])
	directory := root
	if len(paths) >= 3 {
		directory = resolveLocationPath(root, paths[2])
	}
	canonical := directory
	if gitDirectory != commonDirectory {
		if listing, err := runLocationGit(ctx, directory, "worktree", "list", "--porcelain"); err == nil {
			for line := range strings.SplitSeq(listing, "\n") {
				if main, ok := strings.CutPrefix(line, "worktree "); ok {
					canonical = resolveLocationPath(directory, strings.TrimSpace(main))
					break
				}
			}
		}
	}
	var id string
	if origin, err := runLocationGit(ctx, directory, "remote", "get-url", "origin"); err == nil {
		if remote := normalizeLocationRemote(origin); remote != "" {
			id = hashLocationID("git-remote:" + remote)
		}
	}
	if id == "" {
		id = cachedLocationID(commonDirectory)
	}
	if id == "" {
		if roots, err := runLocationGit(ctx, directory, "rev-list", "--max-parents=0", "HEAD"); err == nil {
			id = firstLocationRoot(roots)
		}
	}
	if id == "" {
		id = locationID("", worktree.Resolve(canonical))
	}
	return locationProject{ID: id, Directory: directory, Canonical: canonical, VCS: "git"}, true
}

func runLocationGit(ctx context.Context, directory string, arguments ...string) (string, error) {
	output, err := locationGitCommand(ctx, directory, arguments...).Output()
	return string(output), err
}

var developerGit = sync.OnceValue(func() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/usr/bin/xcrun", "--find", "git").Output()
	path := strings.TrimSuffix(string(output), "\n")
	if err != nil || !filepath.IsAbs(path) {
		return ""
	}
	return path
})

func locationGitCommand(ctx context.Context, directory string, arguments ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", arguments...)
	if runtime.GOOS == "darwin" && cmd.Path == "/usr/bin/git" {
		// Resolve Apple's developer-tools launcher once. Git selected by PATH still wins.
		if path := developerGit(); path != "" {
			if selected, err := exec.LookPath(path); err == nil {
				cmd.Path = selected
			}
		}
	}
	cmd.Dir = directory
	// History lookup uses local objects even in a partial clone. An empty allowlist
	// also blocks transport helpers on Git versions without GIT_NO_LAZY_FETCH.
	cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_OPTIONAL_LOCKS=0")
	return cmd
}

func locationHgCommand(ctx context.Context, directory string, arguments ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "hg", arguments...)
	cmd.Dir = directory
	// Workspace operations must not load repository hooks or extensions.
	cmd.Env = append(cmd.Environ(), "HGPLAIN=1", "HGRCSKIPREPO=1", "HGRCPATH="+os.DevNull)
	return cmd
}

func resolveLocationPath(directory, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(directory, path)
}

func cachedLocationID(metadataDir string) string {
	const maxIDBytes = 4096
	path := filepath.Join(metadataDir, "opencode")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxIDBytes {
		return ""
	}
	file, err := openLocationID(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(file, maxIDBytes+1))
	if err != nil || len(data) > maxIDBytes {
		return ""
	}
	id := strings.TrimSpace(string(data))
	if strings.ContainsFunc(id, func(r rune) bool { return r < ' ' || r == '\x7f' }) {
		return ""
	}
	return id
}

func firstLocationRoot(output string) string {
	roots := strings.Fields(output)
	slices.Sort(roots)
	if len(roots) == 0 {
		return ""
	}
	return roots[0]
}

var locationSCPRemote = regexp.MustCompile(`^(?:[^@/:]+@)?([^/:]+):(.+)$`)

func normalizeLocationRemote(input string) string {
	value := strings.TrimSpace(input)
	var host, name string
	if parsed, err := whatwgurl.Parse(value); err == nil {
		if parsed.Scheme() == "file" {
			return ""
		}
		host, name = parsed.Hostname(), parsed.Pathname()
	} else if match := locationSCPRemote.FindStringSubmatch(value); match != nil {
		host, name = match[1], match[2]
	}
	name = strings.TrimLeft(name, "/")
	if strings.HasSuffix(name, ".git/") {
		name = strings.TrimSuffix(name, ".git/")
	} else {
		name = strings.TrimSuffix(name, ".git")
	}
	name = strings.TrimRight(name, "/")
	if host == "" || name == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + name
}

func locationID(id, directory string) string {
	if id != "" {
		return id
	}
	return hashLocationID("directory:" + directory)
}

func hashLocationID(input string) string {
	sum := sha1.Sum([]byte(input))
	return hex.EncodeToString(sum[:])
}
