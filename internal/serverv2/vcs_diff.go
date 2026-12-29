package serverv2

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	vcsFullContext = 2147483647
	vcsPatchBudget = 10_000_000
	vcsEmptyRule   = "==================================================================="
)

type vcsDiffQuery struct {
	mode      string
	base      *string
	context   int64
	untracked string
}

type vcsFileDiff struct {
	vcsFileStatus
	Patch string `json:"patch"`
	More  bool   `json:"more,omitempty"`
}

func (routes vcsRoutes) diff(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	query, invalid := parseVCSDiffQuery(r.URL.RawQuery)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	ctx := r.Context()
	rows := []vcsFileDiff{}
	if root := vcsGitWorktree(ctx, directory); root != "" {
		var reason string
		rows, reason = vcsGitDiff(ctx, directory, root, query)
		if reason != "" {
			writeVCSUnavailable(w, reason)
			return
		}
	}
	writeJSON(w, http.StatusOK, vcsResponse[[]vcsFileDiff]{location, rows})
}

func parseVCSDiffQuery(raw string) (vcsDiffQuery, *invalidRequestError) {
	query := vcsDiffQuery{untracked: "files"}
	mode, reason := queryString(raw, "mode")
	switch {
	case reason != "":
		return query, invalidRequest("Query", "mode", "Expected Vcs.Mode")
	case mode == nil:
		return query, invalidRequest("Query", "mode", "Missing key")
	case *mode != "working" && *mode != "branch" && *mode != "committed":
		return query, invalidRequest("Query", "mode", "Expected Vcs.Mode")
	}
	query.mode = *mode
	query.base, reason = queryString(raw, "base")
	if reason != "" {
		return query, invalidRequest("Query", "base", reason)
	}
	lines, invalid := parseDiffContext(raw)
	if invalid != nil {
		return query, invalid
	}
	query.context = lines
	if value, reason := queryString(raw, "untracked"); reason != "" {
		return query, invalidRequest("Query", "untracked", "Expected Vcs.Untracked")
	} else if value != nil {
		if *value != "files" && *value != "folders" {
			return query, invalidRequest("Query", "untracked", "Expected Vcs.Untracked")
		}
		query.untracked = *value
	}
	return query, nil
}

func parseDiffContext(raw string) (int64, *invalidRequestError) {
	value, reason := queryString(raw, "context")
	if reason != "" {
		return 0, invalidRequest("Query", "context", reason)
	}
	if value == nil {
		return vcsFullContext, nil
	}
	lines, ok := parseQueryInteger(*value)
	if !ok {
		return 0, invalidRequest("Query", "context", "Expected an integer")
	}
	if lines < 0 {
		return 0, invalidRequest("Query", "context", "Expected a value greater than or equal to 0")
	}
	return lines, nil
}

func vcsGitDiff(ctx context.Context, directory, root string, query vcsDiffQuery) ([]vcsFileDiff, string) {
	ref, target, reason := vcsDiffRevisions(ctx, directory, query)
	if reason != "" || (ref == "" && query.mode == "committed") {
		return []vcsFileDiff{}, reason
	}
	var tracked, pending []vcsGitItem
	var stats map[string]vcsGitStat
	var patches map[string]string
	var more, capped bool
	if ref != "" {
		arguments := append([]string{"--raw"}, vcsDiffArguments(ref, target, ".")...)
		metadata, patch, truncated, err := vcsReadGitPatch(ctx, directory, nil, query.context, false, arguments...)
		if err != nil {
			return nil, "Unable to list Git changes"
		}
		tracked, stats = vcsGitDiffMetadata(metadata)
		patches = vcsGitPatchChunks(patch, tracked, truncated)
		capped = truncated
	}
	if target == "" {
		pending, more = vcsGitStatusItems(ctx, directory, root, query.untracked)
	}
	items := tracked
	if ref == "" {
		items = pending
	} else {
		for _, item := range pending {
			if _, tracked := stats[item.File]; item.Code == "??" && !tracked {
				items = append(items, item)
			}
		}
	}
	rows := vcsGitDiffRows(ctx, root, ref, target, query.context, items, stats, patches, capped)
	if more {
		rows = append(rows, vcsFileDiff{vcsFileStatus: vcsFileStatus{File: vcsGitScopePrefix(directory, root) + "/", Status: "added"}, More: true})
	}
	return rows, ""
}

func vcsDiffRevisions(ctx context.Context, directory string, query vcsDiffQuery) (ref, target, reason string) {
	if !vcsGitHasHead(ctx, directory) {
		return "", "", ""
	}
	if query.mode == "working" {
		return "HEAD", "", ""
	}
	base := ""
	if query.base != nil {
		base = *query.base
	} else if branch := vcsGitDefaultBranch(ctx, directory); branch != nil {
		base = branch.Ref
	}
	if base == "" {
		return "", "", "No review base available"
	}
	if commit := vcsGitResolveCommit(ctx, directory, base); vcsGitObjectID.MatchString(commit) {
		output, err := runVCSGit(ctx, directory, "merge-base", commit, "HEAD")
		if resolved := trimVCSString(output); err == nil && vcsGitObjectID.MatchString(resolved) {
			ref = resolved
		}
	}
	if ref == "" {
		return "", "", "No merge base available for " + base
	}
	if query.mode == "committed" {
		target = "HEAD"
	}
	return ref, target, ""
}

// Git emits raw name/status records followed by numstat records when both
// formats are selected. All records describe the same diff as the patches.
func vcsGitDiffMetadata(records []string) ([]vcsGitItem, map[string]vcsGitStat) {
	var items []vcsGitItem
	for len(records) >= 2 && strings.HasPrefix(records[0], ":") {
		header, file := records[0], records[1]
		code := header[strings.LastIndexByte(header, ' ')+1:]
		items = append(items, vcsGitItem{File: file, Code: code, Status: vcsGitKind(code)})
		records = records[2:]
	}
	return items, vcsGitParseNumstat(slices.Values(records))
}

func vcsGitDiffRows(ctx context.Context, root, ref, target string, lines int64, items []vcsGitItem, stats map[string]vcsGitStat, patches map[string]string, capped bool) []vcsFileDiff {
	var untrackedStats map[string]vcsGitStat
	var untrackedPatches map[string]string
	if target == "" {
		untrackedStats, untrackedPatches = vcsGitBatchUntracked(ctx, root, items, stats, &lines)
	}
	vcsGitSortItems(items)
	rows := make([]vcsFileDiff, 0, len(items))
	remaining := vcsPatchBudget
	for _, item := range items {
		stat, known := stats[item.File]
		if !known {
			stat, known = untrackedStats[item.File]
		}
		patch := ""
		untracked := ref == "" || item.Code == "??"
		if untracked && remaining > 0 && filepath.IsLocal(item.File) && !strings.HasSuffix(item.File, "/") {
			patch = untrackedPatches[item.File]
			if patch == "" {
				metadata, text, clipped, err := vcsReadGitPatch(ctx, root, nil, lines, true, "--", "/dev/null", item.File)
				if !clipped && err == nil {
					patch = text
				}
				if !known && item.Status == "added" && len(metadata) > 0 {
					stat, _, known = parseVCSGitStat(metadata[0])
				}
			}
		} else if !untracked && remaining > 0 {
			patch = patches[item.File]
			if patch == "" && !capped {
				_, text, clipped, err := vcsReadGitPatch(ctx, root, nil, lines, false, vcsDiffArguments(ref, target, ":(literal)"+item.File)...)
				if !clipped && err == nil {
					patch = text
				}
			}
		}
		if !known && target == "" && item.Status == "added" {
			stat = vcsGitUntrackedNumstat(ctx, root, item.File)
		}
		if patch == "" || len(patch) > remaining {
			if len(patch) > remaining {
				remaining = 0
			}
			patch = vcsEmptyPatch(item.File)
		}
		remaining = max(0, remaining-len(patch))
		rows = append(rows, vcsFileDiff{vcsFileStatus: vcsFileStatus{File: item.File, vcsGitStat: stat, Status: item.Status}, Patch: patch})
	}
	return rows
}

func vcsDiffArguments(ref, target, pathspec string) []string {
	args := []string{ref}
	if target != "" {
		args = append(args, target)
	}
	return append(args, "--", pathspec)
}

// The NUL-delimited metadata ends at an empty record. Apply the byte limit
// only to the patch so a large file cannot hide the line counts or names.
func vcsReadGitPatch(ctx context.Context, directory string, environment []string, lines int64, noIndex bool, arguments ...string) (metadata []string, patch string, capped bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := []string{"diff", "--numstat", "--patch", "-z", "--no-ext-diff", "--no-textconv", "--no-renames",
		"--color=never", "--unified=" + strconv.FormatInt(lines, 10)}
	if noIndex {
		args = append(args, "--no-index")
	}
	command := locationGitCommand(ctx, directory, vcsGitArguments(append(args, arguments...)...)...)
	command.Env = append(command.Env, environment...)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, "", false, err
	}
	if err := command.Start(); err != nil {
		return nil, "", false, err
	}
	reader := bufio.NewReader(stdout)
	for {
		record, readErr := reader.ReadString(0)
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				err = readErr
				cancel()
			}
			break
		}
		if record == "\x00" {
			data, readErr := io.ReadAll(io.LimitReader(reader, vcsPatchBudget+1))
			capped = len(data) > vcsPatchBudget
			patch = strings.ToValidUTF8(string(data[:min(len(data), vcsPatchBudget)]), "\uFFFD")
			err = readErr
			if capped || err != nil {
				cancel()
			}
			break
		}
		metadata = append(metadata, record[:len(record)-1])
	}
	waitErr := command.Wait()
	var exit *exec.ExitError
	noIndexChanged := noIndex && errors.As(waitErr, &exit) && exit.ExitCode() == 1
	if !capped && !noIndexChanged {
		err = errors.Join(err, waitErr)
	}
	return metadata, patch, capped, err
}

func vcsGitPatchChunks(text string, items []vcsGitItem, capped bool) map[string]string {
	patches := make(map[string]string, len(items))
	headers := make(map[string]string, 4*len(items))
	for _, item := range items {
		before, after := "a/"+item.File, "b/"+item.File
		headers["diff --git "+before+" "+after] = item.File
		headers["diff --git "+strconv.Quote(before)+" "+strconv.Quote(after)] = item.File
		headers["diff --git "+item.File+" "+item.File] = item.File
		quoted := strconv.Quote(item.File)
		headers["diff --git "+quoted+" "+quoted] = item.File
	}
	for strings.HasPrefix(text, "diff --git ") {
		end := len(text)
		if boundary := strings.Index(text, "\ndiff --git "); boundary >= 0 {
			end = boundary + 1
		} else if capped {
			break
		}
		chunk := text[:end]
		text = text[end:]
		header, _, _ := strings.Cut(chunk, "\n")
		if file := headers[header]; file != "" {
			patches[file] += chunk
		}
	}
	return patches
}

func vcsEmptyPatch(file string) string {
	return fmt.Sprintf("Index: %s\n%s\n--- %s\t\n+++ %s\t\n", file, vcsEmptyRule, file, file)
}
