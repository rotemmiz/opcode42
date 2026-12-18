package serverv2

import (
	"context"
	"iter"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type vcsGitItem struct {
	File   string
	Code   string
	Status string
}

type vcsGitStat struct {
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
}

type vcsFileStatus struct {
	File string `json:"file"`
	vcsGitStat
	Status string `json:"status"`
}

func (routes vcsRoutes) status(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := nativeWorkspaceLocation(w, r, routes.cwd)
	if !ok {
		return
	}
	ctx := r.Context()
	result := []vcsFileStatus{}
	if root := vcsGitWorktree(ctx, directory); root != "" {
		items, _ := vcsGitStatusItems(ctx, directory, root, "files")
		var tracked map[string]vcsGitStat
		if vcsGitHasHead(ctx, directory) {
			output, _ := runVCSGit(ctx, directory, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z", "HEAD", "--", ".")
			tracked = vcsGitParseNumstat(strings.SplitSeq(output, "\x00"))
		}
		untracked, _ := vcsGitBatchUntracked(ctx, root, items, tracked, nil)
		vcsGitSortItems(items)
		for _, item := range items {
			stat, known := tracked[item.File]
			if !known && item.Status == "added" {
				stat, known = untracked[item.File]
				if !known {
					stat = vcsGitUntrackedNumstat(ctx, root, item.File)
				}
			}
			result = append(result, vcsFileStatus{File: item.File, vcsGitStat: stat, Status: item.Status})
		}
	}
	writeJSON(w, http.StatusOK, vcsResponse[[]vcsFileStatus]{location, result})
}

func vcsGitKind(code string) string {
	switch {
	case code == "??":
		return "added"
	case strings.Contains(code, "U"):
		return "modified"
	case strings.Contains(code, "A") && !strings.Contains(code, "D"):
		return "added"
	case strings.Contains(code, "D") && !strings.Contains(code, "A"):
		return "deleted"
	default:
		return "modified"
	}
}

func vcsGitSortItems(items []vcsGitItem) {
	order := collate.New(language.English)
	slices.SortStableFunc(items, func(a, b vcsGitItem) int { return order.CompareString(a.File, b.File) })
}

func vcsGitScopePrefix(directory, root string) string {
	if resolved, err := filepath.EvalSymlinks(directory); err == nil {
		directory = resolved
	}
	prefix, err := filepath.Rel(root, directory)
	if err != nil || prefix == "." || !filepath.IsLocal(prefix) {
		return ""
	}
	return filepath.ToSlash(prefix)
}

func vcsGitStatusItems(ctx context.Context, directory, root, untracked string) (items []vcsGitItem, more bool) {
	if untracked != "folders" {
		return vcsGitPorcelain(ctx, directory, "all", nil), false
	}
	items = vcsGitPorcelain(ctx, directory, "normal", nil)
	prefix := vcsGitScopePrefix(directory, root)
	if prefix == "" || !slices.ContainsFunc(items, func(item vcsGitItem) bool {
		return item.Code == "??" && strings.HasSuffix(item.File, "/") && strings.HasPrefix(prefix+"/", item.File)
	}) {
		return items, false
	}

	// Git can fold the selected directory into an ancestor entry. Re-query its
	// immediate children so the caller can still open the folded directory.
	entries, err := os.ReadDir(directory)
	if err != nil {
		return items, false
	}
	const maxEntries, maxScanned = 500, 5000
	deadline := time.Now().Add(time.Second)
	expanded := make([]vcsGitItem, 0, min(len(entries), maxEntries))
	checked := 0
	for checked < len(entries) && len(expanded) < maxEntries && checked < maxScanned && time.Now().Before(deadline) {
		end := min(checked+maxEntries, len(entries))
		names := make([]string, 0, end-checked)
		for _, entry := range entries[checked:end] {
			names = append(names, ":(literal)"+entry.Name())
		}
		expanded = append(expanded, vcsGitPorcelain(ctx, directory, "normal", names)...)
		checked = end
	}
	return expanded[:min(len(expanded), maxEntries)], len(expanded) > maxEntries || checked < len(entries)
}

func vcsGitPorcelain(ctx context.Context, directory, untracked string, pathspecs []string) []vcsGitItem {
	if len(pathspecs) == 0 {
		pathspecs = []string{"."}
	}
	output, err := runVCSGit(ctx, directory, append([]string{
		"status", "--porcelain=v1", "--untracked-files=" + untracked, "--no-renames", "-z", "--",
	}, pathspecs...)...)
	if err != nil {
		return nil
	}
	var items []vcsGitItem
	for entry := range strings.SplitSeq(output, "\x00") {
		if len(entry) <= 3 {
			continue
		}
		code := entry[:2]
		items = append(items, vcsGitItem{File: entry[3:], Code: code, Status: vcsGitKind(code)})
	}
	return items
}

func vcsGitParseNumstat(records iter.Seq[string]) map[string]vcsGitStat {
	stats := map[string]vcsGitStat{}
	for entry := range records {
		stat, file, ok := parseVCSGitStat(entry)
		if ok && file != "" {
			stats[file] = stat
		}
	}
	return stats
}

func vcsGitBatchUntracked(ctx context.Context, root string, items []vcsGitItem, known map[string]vcsGitStat, lines *int64) (map[string]vcsGitStat, map[string]string) {
	var files []vcsGitItem
	var paths strings.Builder
	for _, item := range items {
		if _, counted := known[item.File]; counted || item.Status != "added" || !filepath.IsLocal(item.File) {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, item.File))
		if err != nil || !info.Mode().IsRegular() || info.Size() > vcsPatchBudget/2 {
			continue
		}
		files = append(files, item)
		paths.WriteString(item.File)
		paths.WriteByte(0)
	}
	if len(files) < 2 {
		return nil, nil
	}
	scratch, err := os.MkdirTemp("", "opcode42-vcs-untracked-")
	if err != nil {
		return nil, nil
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	// Git writes an empty blob for intent-to-add. Isolate both it and the index.
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(scratch, "index"), "GIT_OBJECT_DIRECTORY=" + scratch}
	add := locationGitCommand(ctx, root, vcsGitArguments("--literal-pathspecs", "-c", "core.splitIndex=false",
		"add", "--intent-to-add", "--force", "--sparse", "--ignore-errors", "--pathspec-from-file=-", "--pathspec-file-nul")...)
	add.Env = append(add.Env, env...)
	add.Stdin = strings.NewReader(paths.String())
	if err := add.Run(); err != nil {
		return nil, nil
	}
	if lines == nil {
		diff := locationGitCommand(ctx, root, vcsGitArguments("diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z")...)
		diff.Env = append(diff.Env, env...)
		output, _ := diff.Output()
		return vcsGitParseNumstat(strings.SplitSeq(string(output), "\x00")), nil
	}
	metadata, patch, capped, err := vcsReadGitPatch(ctx, root, env, *lines, false)
	if err != nil {
		return nil, nil
	}
	_, stats := vcsGitDiffMetadata(metadata)
	patches := vcsGitPatchChunks(patch, files, capped)
	for file, chunk := range patches {
		if !strings.HasPrefix(chunk, "diff --git a/"+file+" b/"+file+"\n") {
			delete(patches, file)
		}
	}
	return stats, patches
}

func vcsGitUntrackedNumstat(ctx context.Context, root, file string) vcsGitStat {
	if strings.HasSuffix(file, "/") || !filepath.IsLocal(file) {
		return vcsGitStat{}
	}
	// A successful no-index comparison with differences exits 1. The output
	// carries the counts, with a dash in each count for binary files.
	output, _ := runVCSGit(ctx, root, "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--numstat", "--", "/dev/null", file)
	if len(output) > 4096 {
		return vcsGitStat{}
	}
	stat, _, _ := parseVCSGitStat(output)
	return stat
}

func parseVCSGitStat(entry string) (vcsGitStat, string, bool) {
	added, rest, ok := strings.Cut(entry, "\t")
	if !ok {
		return vcsGitStat{}, "", false
	}
	deleted, file, ok := strings.Cut(rest, "\t")
	if !ok {
		return vcsGitStat{}, "", false
	}
	return vcsGitStat{Additions: vcsGitLineCount(added), Deletions: vcsGitLineCount(deleted)}, file, true
}

func vcsGitLineCount(value string) int {
	count, err := strconv.Atoi(value)
	if err != nil || count < 0 {
		return 0
	}
	return count
}
