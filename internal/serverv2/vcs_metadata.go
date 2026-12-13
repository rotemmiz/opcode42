package serverv2

import (
	"context"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/rotemmiz/opcode42/internal/project"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

type vcsRoutes struct {
	cwd       string
	projects  *project.Catalog
	locations *locationLifecycle
	events    *eventFeed
}

type vcsResponse[T any] struct {
	Location sessionLocation `json:"location"`
	Data     T               `json:"data"`
}

type vcsInfo struct {
	Provider string        `json:"provider,omitempty"`
	Branch   vcsBranchInfo `json:"branch"`
}

type vcsBranchInfo struct {
	Current string `json:"current,omitempty"`
	Default string `json:"default,omitempty"`
}

type vcsBranchRef struct {
	Name string `json:"name"`
	Ref  string `json:"ref"`
}

type vcsReviewBase struct {
	vcsBranchRef
	Source string `json:"source"`
}

func (routes vcsRoutes) get(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	ctx := r.Context()
	found := resolveLiveLocationProject(ctx, worktree.Resolve(directory))
	var result vcsInfo
	switch found.VCS {
	case "hg":
		result.Provider = "hg"
		result.Branch.Default = "default"
		if branch, err := locationHgCommand(ctx, found.Directory, "branch").Output(); err == nil {
			result.Branch.Current = trimVCSString(string(branch))
		}
	case "git":
		result.Provider = "git"
		result.Branch.Current = vcsGitBranch(ctx, directory)
		if branch := vcsGitDefaultBranch(ctx, directory); branch != nil {
			result.Branch.Default = branch.Name
		}
	}
	writeJSON(w, http.StatusOK, vcsResponse[vcsInfo]{location, result})
}

func (routes vcsRoutes) base(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	ctx := r.Context()
	var result *vcsReviewBase
	if vcsGitWorktree(ctx, directory) != "" && vcsGitHasHead(ctx, directory) {
		var message string
		result, message = vcsGitReviewBase(ctx, directory)
		if message != "" {
			writeVCSUnavailable(w, message)
			return
		}
	}
	writeJSON(w, http.StatusOK, vcsResponse[*vcsReviewBase]{location, result})
}

func (routes vcsRoutes) branches(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	search, reason := queryString(r.URL.RawQuery, "search")
	if reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "search", reason))
		return
	}
	limit := 50
	if value, reason := queryString(r.URL.RawQuery, "limit"); reason != "" {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "limit", reason))
		return
	} else if value != nil {
		requested, reason := sessionLimit(*value)
		if reason != "" {
			writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "limit", reason))
			return
		}
		limit = min(requested, 100)
	}
	result := []string{}
	ctx := r.Context()
	if vcsGitWorktree(ctx, directory) != "" {
		result = vcsGitBranches(ctx, directory, search, limit)
	}
	writeJSON(w, http.StatusOK, vcsResponse[[]string]{location, result})
}

func writeVCSUnavailable(w http.ResponseWriter, message string) {
	writeVCSServiceUnavailable(w, "vcs", message)
}

func writeVCSServiceUnavailable(w http.ResponseWriter, service, message string) {
	writeJSON(w, http.StatusServiceUnavailable, struct {
		apiError
		Service string `json:"service"`
	}{apiError{Tag: "ServiceUnavailableError", Message: message}, service})
}

func vcsGitWorktree(ctx context.Context, directory string) string {
	output, err := runVCSGit(ctx, directory, "rev-parse", "--show-toplevel")
	root := strings.TrimSuffix(output, "\n")
	if err != nil || !filepath.IsAbs(root) {
		return ""
	}
	return filepath.Clean(root)
}

func runVCSGit(ctx context.Context, directory string, args ...string) (string, error) {
	return runLocationGit(ctx, directory, vcsGitArguments(args...)...)
}

func vcsGitArguments(args ...string) []string {
	return append([]string{
		"--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "core.longpaths=true", "-c", "core.quotepath=false",
		"-c", "log.showSignature=false",
	}, args...)
}

func vcsGitBranch(ctx context.Context, directory string) string {
	output, err := runVCSGit(ctx, directory, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return trimVCSString(output)
}

func vcsGitBranches(ctx context.Context, directory string, search *string, limit int) []string {
	lower := cases.Lower(language.Und)
	var needle string
	if search != nil {
		needle = lower.String(trimVCSString(*search))
	}
	refs := vcsGitLines(ctx, directory, "for-each-ref", "--sort=refname", "--sort=-committerdate",
		"--format=%(refname:lstrip=2)%00%(symref)", "refs/heads", "refs/remotes")
	branches := make([]string, 0, min(limit, len(refs)))
	for _, ref := range refs {
		name, symbolic, found := strings.Cut(ref, "\x00")
		if !found || name == "" || symbolic != "" || (needle != "" && !strings.Contains(lower.String(name), needle)) {
			continue
		}
		branches = append(branches, name)
		if len(branches) == limit {
			break
		}
	}
	return branches
}

func vcsGitDefaultBranch(ctx context.Context, directory string) *vcsBranchRef {
	remotes := vcsGitLines(ctx, directory, "remote")
	if len(remotes) > 0 {
		remote := remotes[0]
		if slices.Contains(remotes, "origin") {
			remote = "origin"
		} else if slices.Contains(remotes, "upstream") {
			remote = "upstream"
		}
		output, err := runVCSGit(ctx, directory, "symbolic-ref", "refs/remotes/"+remote+"/HEAD")
		if err == nil {
			ref := strings.TrimPrefix(trimVCSString(output), "refs/remotes/")
			if name, found := strings.CutPrefix(ref, remote+"/"); found && name != "" {
				return &vcsBranchRef{Name: name, Ref: ref}
			}
		}
	}
	branches := vcsGitLines(ctx, directory, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads")
	configured, _ := runVCSGit(ctx, directory, "config", "init.defaultBranch")
	for _, name := range []string{trimVCSString(configured), "main", "master"} {
		if name != "" && slices.Contains(branches, name) {
			return &vcsBranchRef{Name: name, Ref: name}
		}
	}
	return nil
}

func vcsGitReviewBase(ctx context.Context, directory string) (*vcsReviewBase, string) {
	const chooseBase = "Choose a review base"
	current := vcsGitBranch(ctx, directory)
	if current == "" {
		return nil, chooseBase
	}
	if commit, origin := vcsGitBranchCreation(ctx, directory, current); origin != "" {
		candidate := vcsGitNamedRef(ctx, directory, origin)
		if candidate != nil && candidate.Name != current &&
			vcsGitAncestor(ctx, directory, commit, "HEAD") && vcsGitAncestor(ctx, directory, commit, candidate.Ref) {
			return &vcsReviewBase{*candidate, "reflog"}, ""
		}
	}
	root := vcsGitDefaultBranch(ctx, directory)
	if root == nil || root.Name != current {
		return nil, chooseBase
	}
	candidate := vcsGitNamedRef(ctx, directory, root.Ref)
	if candidate == nil {
		return nil, "The default review base is unavailable"
	}
	return &vcsReviewBase{vcsBranchRef{Name: root.Name, Ref: candidate.Ref}, "default"}, ""
}

func vcsGitBranchCreation(ctx context.Context, directory, branch string) (string, string) {
	const creationPrefix = "branch: Created from "
	var commit, origin string
	for _, entry := range vcsGitLines(ctx, directory, "reflog", "show", "--max-count=256", "--format=%H%x00%gs", "refs/heads/"+branch) {
		sha, message, _ := strings.Cut(entry, "\x00")
		if strings.HasPrefix(message, "Branch: renamed ") {
			return "", ""
		}
		if hint, found := strings.CutPrefix(message, creationPrefix); found && origin == "" {
			commit, origin = sha, hint
		}
	}
	return commit, origin
}

func vcsGitNamedRef(ctx context.Context, directory, input string) *vcsBranchRef {
	if input == "HEAD" || strings.HasSuffix(input, "/HEAD") || strings.ContainsFunc(input, func(r rune) bool {
		return strings.ContainsRune("~^:@{}", r) || vcsWhitespace(r)
	}) {
		return nil
	}
	output, err := runVCSGit(ctx, directory, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", input)
	ref := trimVCSString(output)
	if err != nil || strings.HasSuffix(ref, "/HEAD") {
		return nil
	}
	name, local := strings.CutPrefix(ref, "refs/heads/")
	if !local {
		remote, ok := strings.CutPrefix(ref, "refs/remotes/")
		if !ok {
			return nil
		}
		_, name, _ = strings.Cut(remote, "/")
	}
	if name == "" || vcsGitResolveCommit(ctx, directory, ref) == "" {
		return nil
	}
	return &vcsBranchRef{Name: name, Ref: ref}
}

var vcsGitObjectID = regexp.MustCompile(`^[a-f0-9]{40,64}$`)

func vcsGitAncestor(ctx context.Context, directory, commit, ref string) bool {
	if !vcsGitObjectID.MatchString(commit) {
		return false
	}
	_, err := runVCSGit(ctx, directory, "merge-base", "--is-ancestor", commit, ref)
	return err == nil
}

func vcsGitHasHead(ctx context.Context, directory string) bool {
	_, err := runVCSGit(ctx, directory, "rev-parse", "--verify", "HEAD")
	return err == nil
}

func vcsGitResolveCommit(ctx context.Context, directory, ref string) string {
	output, err := runVCSGit(ctx, directory, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return ""
	}
	return trimVCSString(output)
}

func vcsGitLines(ctx context.Context, directory string, args ...string) []string {
	output, err := runVCSGit(ctx, directory, args...)
	if err != nil {
		return nil
	}
	var lines []string
	for line := range strings.SplitSeq(output, "\n") {
		if line := trimVCSString(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func trimVCSString(value string) string { return strings.TrimFunc(value, vcsWhitespace) }

func vcsWhitespace(r rune) bool { return r == '\ufeff' || (unicode.IsSpace(r) && r != '\u0085') }
