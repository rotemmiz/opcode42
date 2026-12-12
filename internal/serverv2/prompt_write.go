package serverv2

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

func writeToolDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: "write", Description: "Write the full contents of a file, creating it and any missing parent directories.",
		InputSchema: map[string]any{
			"type": "object", "required": []string{"path", "content"}, "additionalProperties": false,
			"properties": map[string]any{"path": map[string]string{"type": "string"}, "content": map[string]string{"type": "string"}},
		},
	}
}

type writePreimage struct {
	info    os.FileInfo
	preview []byte
	digest  [sha256.Size]byte
	capped  bool
}

func (tools *promptTools) writeFile(ctx context.Context, turn promptExecution, messageID, agent string, span *assistantSpan) (
	[]json.RawMessage, map[string]any, error,
) {
	var input struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := json.Unmarshal(span.State.Input, &input); err != nil || input.Path == "" || input.Content == nil {
		return nil, nil, shellToolFault("A write path and file content are required")
	}
	directory := worktree.Resolve(resolveLocationPath(turn.runtime.writer.cwd, turn.directory()))
	projectRoot := worktree.Root(directory)
	if projectRoot == string(filepath.Separator) {
		projectRoot = directory
	}
	requested := resolveLocationPath(directory, input.Path)
	target, err := shellPermissionPath("", requested)
	if err != nil {
		return nil, nil, err
	}
	resource, external := writePermissionPaths(projectRoot, requested)
	resolvedResource, resolvedExternal := writePermissionPaths(projectRoot, target)
	scope := []string{}
	for _, candidate := range []string{external, resolvedExternal} {
		if candidate != "" && !slices.Contains(scope, candidate) {
			scope = append(scope, candidate)
		}
	}
	source := &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}
	if len(scope) != 0 {
		if err := tools.authorizeWrite(ctx, turn.row.ID, permissionInput{
			Action: "external_directory", Resources: scope, Save: &scope, Source: source, Agent: &agent,
		}); err != nil {
			return nil, nil, err
		}
	}
	root, name, err := openWriteParent(target)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	before, err := readWritePreimage(root, name)
	if err != nil {
		return nil, nil, err
	}
	change, err := previewWrite(ctx, resource, before, *input.Content)
	if err != nil {
		return nil, nil, err
	}
	save := []string{"*"}
	resources := []string{resource}
	if resolvedResource != resource {
		resources = append(resources, resolvedResource)
	}
	if err := tools.authorizeWrite(ctx, turn.row.ID, permissionInput{
		Action: "edit", Resources: resources, Save: &save, Source: source, Agent: &agent,
		Metadata: map[string]any{"files": []vcsFileDiff{change}},
	}); err != nil {
		return nil, nil, err
	}

	defer turn.runtime.writer.lockMutations()()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !turn.current() {
		return nil, nil, shellToolFault("The session ended before the write")
	}
	resolved, err := shellPermissionPath("", requested)
	if err != nil || resolved != target || !writeRootUnchanged(root) {
		return nil, nil, shellToolFault("The write path changed before approval")
	}
	if err := installWrite(root, name, *input.Content, before); err != nil {
		return nil, nil, err
	}
	result := "Wrote file successfully: "
	if before.info == nil {
		result = "Created file successfully: "
	}
	content, err := shellTextContent([]string{result + resource})
	return content, map[string]any{"truncated": false}, err
}

func writePermissionPaths(root, target string) (resource, external string) {
	if relative, inside := containedWorkspacePath(root, target); inside {
		return filepath.ToSlash(relative), ""
	}
	return filepath.ToSlash(target), filepath.ToSlash(filepath.Join(filepath.Dir(target), "*"))
}

func (tools *promptTools) authorizeWrite(ctx context.Context, sessionID string, input permissionInput) error {
	decision, err := tools.permissions.authorize(ctx, sessionID, input)
	if err != nil || decision.Effect == permissionAllow {
		return err
	}
	if decision.Message != "" {
		return shellToolFault("%s", decision.Message)
	}
	return shellToolFault("Write permission denied")
}

func openWriteParent(target string) (*os.Root, string, error) {
	for parent := filepath.Dir(target); ; parent = filepath.Dir(parent) {
		root, err := os.OpenRoot(parent)
		if errors.Is(err, os.ErrNotExist) && parent != filepath.Dir(parent) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		name, err := filepath.Rel(parent, target)
		if err != nil {
			_ = root.Close()
			return nil, "", err
		}
		return root, name, nil
	}
}

func writeRootUnchanged(root *os.Root) bool {
	opened, err := root.Stat(".")
	if err != nil {
		return false
	}
	current, err := os.Stat(root.Name())
	return err == nil && os.SameFile(opened, current)
}

func readWritePreimage(root *os.Root, name string) (writePreimage, error) {
	file, err := openWorkspaceFile(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return writePreimage{}, nil
	}
	if err != nil {
		return writePreimage{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return writePreimage{}, err
	}
	if !info.Mode().IsRegular() {
		return writePreimage{}, shellToolFault("The write target is not a regular file")
	}
	hash := sha256.New()
	preview, err := io.ReadAll(io.LimitReader(io.TeeReader(file, hash), vcsPatchBudget+1))
	if err != nil {
		return writePreimage{}, err
	}
	before := writePreimage{info: info, preview: preview, capped: len(preview) > vcsPatchBudget}
	if before.capped {
		before.preview = nil
		if _, err := io.Copy(hash, file); err != nil {
			return writePreimage{}, err
		}
	}
	copy(before.digest[:], hash.Sum(nil))
	return before, nil
}

var writePatchHunkHeader = regexp.MustCompile(`(?m)^@@ -([0-9]+)(,[0-9]+)? \+([0-9]+)(,[0-9]+)? @@[^\r\n]*`)

func previewWrite(ctx context.Context, name string, before writePreimage, content string) (vcsFileDiff, error) {
	status := "modified"
	if before.info == nil {
		status = "added"
	}
	change := vcsFileDiff{vcsFileStatus: vcsFileStatus{File: name, Status: status},
		Patch: fmt.Sprintf("Index: %s\n%s\n--- %s\n+++ %s\n", name, vcsEmptyRule, name, name)}
	if before.capped || len(content) > vcsPatchBudget {
		change.More = true
		return change, nil
	}
	state, err := os.MkdirTemp("", "opcode42-write-")
	if err != nil {
		return change, err
	}
	defer func() { _ = os.RemoveAll(state) }()
	if err := os.WriteFile(filepath.Join(state, "before"), before.preview, 0o600); err != nil {
		return change, err
	}
	if err := os.WriteFile(filepath.Join(state, "after"), []byte(content), 0o600); err != nil {
		return change, err
	}
	metadata, patch, capped, err := vcsReadGitPatch(ctx, state, nil, 4, true, "--", "before", "after")
	if errors.Is(err, exec.ErrNotFound) {
		change.More = true
		return change, nil
	}
	if err != nil {
		return change, err
	}
	if len(metadata) != 0 {
		change.vcsGitStat, _, _ = parseVCSGitStat(metadata[0])
	}
	change.More = capped
	if first := strings.Index(patch, "\n@@"); first >= 0 && !capped {
		change.Patch += writePatchHunkHeader.ReplaceAllStringFunc(patch[first+1:], func(line string) string {
			parts := writePatchHunkHeader.FindStringSubmatch(line)
			oldCount, newCount := parts[2], parts[4]
			if oldCount == "" {
				oldCount = ",1"
			}
			if newCount == "" {
				newCount = ",1"
			}
			return "@@ -" + parts[1] + oldCount + " +" + parts[3] + newCount + " @@"
		})
	}
	return change, nil
}

func installWrite(root *os.Root, name, content string, before writePreimage) error {
	parent := filepath.Dir(name)
	if err := root.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	directory, err := root.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer func() { _ = directory.Close() }()
	mode := os.FileMode(0o644)
	if before.info != nil {
		mode = before.info.Mode().Perm()
	}
	staged := ".opcode42-write-" + id.Ascending(id.Job)
	file, err := directory.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() { _ = directory.Remove(staged) }()
	if before.info != nil {
		if err := file.Chmod(mode); err != nil {
			return errors.Join(err, file.Close())
		}
	}
	_, err = io.WriteString(file, content)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	base := filepath.Base(name)
	current, err := readWritePreimage(directory, base)
	if err != nil {
		return err
	}
	if (before.info == nil) != (current.info == nil) || before.digest != current.digest ||
		before.info != nil && (!os.SameFile(before.info, current.info) || before.info.Mode() != current.info.Mode()) {
		return shellToolFault("The file changed before approval")
	}
	if before.info == nil {
		return directory.Link(staged, base)
	}
	writable, err := openWorkspaceWriteAccess(directory, base)
	if err != nil {
		return err
	}
	info, statErr := writable.Stat()
	if err := errors.Join(statErr, writable.Close()); err != nil {
		return err
	}
	if !os.SameFile(before.info, info) {
		return shellToolFault("The file changed before approval")
	}
	return directory.Rename(staged, base)
}
