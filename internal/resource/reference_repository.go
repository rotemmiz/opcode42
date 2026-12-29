package resource

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	whatwgurl "github.com/nlnwa/whatwg-url/url"
)

// ReferenceRepository identifies one daemon-managed checkout by remote and branch.
type ReferenceRepository struct {
	remote   string
	identity string
	key      string
	branch   string
}

var (
	githubReference = regexp.MustCompile(`^github:([^/\s]+)/([^/\s]+)$`)
	scpReference    = regexp.MustCompile(`^(?:[^@/\s]+@)?([^:/\s]+):(.+)$`)
	referenceBranch = regexp.MustCompile(`^[A-Za-z0-9/_.-]+$`)
)

func parseReferenceRepository(input, branch string) (ReferenceRepository, bool) {
	if branch != "" && (!referenceBranch.MatchString(branch) || strings.HasPrefix(branch, "-") || strings.Contains(branch, "..")) {
		return ReferenceRepository{}, false
	}
	value, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(input), "git+"), "#")
	value = strings.TrimRight(value, "/")
	var host, remote string
	var segments []string
	switch {
	case value == "" || strings.HasPrefix(value, "file:"):
		return ReferenceRepository{}, false
	case githubReference.MatchString(value):
		host, segments = "github.com", repositorySegments(strings.TrimPrefix(value, "github:"))
	case strings.Contains(value, "://"):
		parsed, err := whatwgurl.Parse(value)
		if err != nil {
			return ReferenceRepository{}, false
		}
		host, segments, remote = parsed.Host(), repositorySegments(parsed.Pathname()), value
	default:
		if match := scpReference.FindStringSubmatch(value); match != nil {
			host, segments, remote = match[1], repositorySegments(match[2]), value
		} else {
			segments = repositorySegments(value)
			if len(segments) >= 2 && (strings.ContainsAny(segments[0], ".:") || segments[0] == "localhost") {
				host, segments = segments[0], segments[1:]
			} else if len(segments) == 2 {
				host = "github.com"
			}
		}
	}
	host = strings.ToLower(host)
	if host == "" || strings.HasPrefix(host, "-") || len(segments) == 0 {
		return ReferenceRepository{}, false
	}
	hostParts := strings.Split(host, ":")
	for _, part := range append(append([]string(nil), hostParts...), segments...) {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, ":/\\") || strings.ContainsFunc(part, unicode.IsSpace) {
			return ReferenceRepository{}, false
		}
	}
	repository := strings.Join(segments, "/")
	if remote == "" || (host == "github.com" && strings.Contains(value, "://")) {
		remote = "https://" + host + "/" + repository + ".git"
		if host == "github.com" {
			remote = referenceGitHubRemote(remote, repository)
		}
	}
	key := filepath.Join(append(hostParts, segments...)...)
	if branch != "" {
		key += "@" + url.PathEscape(branch)
	}
	return ReferenceRepository{remote: remote, identity: host + "/" + repository, key: key, branch: branch}, true
}

func repositorySegments(path string) []string {
	var segments []string
	for part := range strings.SplitSeq(path, "/") {
		if part = strings.TrimSuffix(strings.TrimSpace(part), ".git"); part != "" {
			segments = append(segments, part)
		}
	}
	return segments
}

func referenceGitHubRemote(fallback, repository string) string {
	base := os.Getenv("OPENCODE_REPO_CLONE_GITHUB_BASE_URL")
	if base != "" {
		configured, err := url.Parse(strings.TrimRight(base, "/") + "/")
		if err == nil {
			if target, err := configured.Parse(repository + ".git"); err == nil {
				return target.String()
			}
		}
	}
	return fallback
}
