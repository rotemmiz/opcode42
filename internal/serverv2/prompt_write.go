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
	"syscall"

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
	permission := permissionInput{Agent: &agent, Source: &permissionSource{Type: "tool", MessageID: messageID, ID: span.ID}}
	change, err := tools.putToolFile(ctx, turn, input.Path, *input.Content, toolWriteOptions{parents: true}, permission)
	if err != nil {
		return nil, nil, err
	}
	if turn.codeModeFileChanged != nil {
		turn.codeModeFileChanged(change)
	}
	result := "Wrote file successfully: "
	if change.Status == "added" {
		result = "Created file successfully: "
	}
	content, err := shellTextContent([]string{result + change.File})
	return content, map[string]any{"truncated": false}, err
}

func (turn promptExecution) fileWorkspace() (string, string) {
	directory := worktree.Resolve(resolveLocationPath(turn.runtime.writer.cwd, turn.directory()))
	projectRoot := worktree.Root(directory)
	if projectRoot == string(filepath.Separator) {
		projectRoot = directory
	}
	return directory, projectRoot
}

// workspaceFilePath keeps lexical paths for display while locating them under
// the canonical workspace for permission checks.
func workspaceFilePath(directory, workspace, requested string) string {
	if relative, inside := containedWorkspacePath(directory, requested); inside {
		return resolveLocationPath(workspace, relative)
	}
	return requested
}

type toolWriteOptions struct {
	parents bool
	append  bool
}

func (tools *promptTools) putToolFile(ctx context.Context, turn promptExecution, path, content string, options toolWriteOptions,
	permission permissionInput,
) (vcsFileDiff, error) {
	file, err := openToolFile(turn, path, func(scopes []string) error {
		return tools.authorizeExternalFiles(ctx, turn.row.ID, scopes, permission.Source, permission.Agent)
	})
	if err != nil {
		return vcsFileDiff{}, err
	}
	defer func() { _ = file.root.Close() }()
	var before writePreimage
	if options.append {
		before.info, err = statAppendTarget(file.root, file.name)
	} else {
		before, err = readWritePreimage(file.root, file.name)
	}
	if err != nil {
		return vcsFileDiff{}, err
	}
	change, err := previewWrite(ctx, file.resources[0], before, content)
	if err != nil {
		return vcsFileDiff{}, err
	}
	if err := tools.authorizePromptTool(ctx, turn.row.ID, file.editPermission(permission, &change)); err != nil {
		return vcsFileDiff{}, err
	}
	return change, file.install(ctx, turn, content, before, options)
}

type openedToolFile struct {
	toolFileTarget
	requested string
	root      *os.Root
	name      string
}

func openToolFile(turn promptExecution, path string, authorizeExternal func([]string) error) (openedToolFile, error) {
	directory, project := turn.fileWorkspace()
	requested := resolveLocationPath(directory, path)
	target, err := resolveToolFile(directory, project, requested)
	if err != nil {
		return openedToolFile{}, err
	}
	if len(target.external) != 0 {
		if err := authorizeExternal(target.external); err != nil {
			return openedToolFile{}, err
		}
	}
	root, name, err := openWriteParent(target.resolved)
	if err != nil {
		return openedToolFile{}, err
	}
	return openedToolFile{toolFileTarget: target, requested: requested, root: root, name: name}, nil
}

func (file openedToolFile) editPermission(permission permissionInput, change *vcsFileDiff) permissionInput {
	permission.Action, permission.Resources, permission.Save = "edit", file.resources, new([]string{"*"})
	if change != nil {
		permission.Metadata = map[string]any{"files": []vcsFileDiff{*change}}
	}
	return permission
}

func (file openedToolFile) install(ctx context.Context, turn promptExecution, content string, before writePreimage, options toolWriteOptions) error {
	defer turn.runtime.writer.lockMutations()()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !turn.current() {
		return shellToolFault("The session ended before the write")
	}
	resolved, err := shellPermissionPath("", file.requested)
	if err != nil || resolved != file.resolved || !writeRootUnchanged(file.root) {
		return shellToolFault("The write path changed before approval")
	}
	if options.append && before.info != nil {
		return appendToolFile(file.root, file.name, content, before.info)
	}
	return installFile(file.root, file.name, strings.NewReader(content), before, options.parents, nil)
}

func statAppendTarget(root *os.Root, name string) (os.FileInfo, error) {
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case info.IsDir():
		return nil, syscall.EISDIR
	case !info.Mode().IsRegular():
		return nil, shellToolFault("The append target is not a regular file")
	default:
		return info, nil
	}
}

func appendToolFile(root *os.Root, name, content string, before os.FileInfo) error {
	file, err := openWorkspaceWriteAccess(root, name, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil && !os.SameFile(before, info) {
		err = shellToolFault("The file changed before approval")
	}
	if err == nil {
		_, err = io.WriteString(file, content)
	}
	return errors.Join(err, file.Close())
}

type toolFileTarget struct {
	resolved  string
	resources []string
	external  []string
}

func resolveToolFile(directory, project, requested string) (toolFileTarget, error) {
	resolved, err := shellPermissionPath("", requested)
	if err != nil {
		return toolFileTarget{}, err
	}
	target := toolFileTarget{resolved: resolved}
	for _, path := range []string{requested, resolved} {
		resource, external := filePermissionPaths(directory, project, path)
		if !slices.Contains(target.resources, resource) {
			target.resources = append(target.resources, resource)
		}
		if external != "" && !slices.Contains(target.external, external) {
			target.external = append(target.external, external)
		}
	}
	return target, nil
}

func (tools *promptTools) authorizeExternalFiles(ctx context.Context, sessionID string, scopes []string, source *permissionSource, agent *string) error {
	if len(scopes) == 0 {
		return nil
	}
	return tools.authorizeWrite(ctx, sessionID, permissionInput{
		Action: "external_directory", Resources: scopes, Save: &scopes, Source: source, Agent: agent,
	})
}

func filePermissionPaths(directory, project, target string) (resource, external string) {
	// The worktree defines the internal boundary. Rules name internal files
	// relative to the session location.
	if relative, err := filepath.Rel(directory, target); err == nil {
		_, insideProject := containedWorkspacePath(project, target)
		if filepath.IsLocal(relative) || insideProject {
			return filepath.ToSlash(relative), ""
		}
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
	return readFilePreimage(root, name, true)
}

func readFilePreimage(root *os.Root, name string, allowLarge bool) (writePreimage, error) {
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
		return writePreimage{info: info}, shellToolFault("The write target is not a regular file")
	}
	if !allowLarge && info.Size() > vcsPatchBudget {
		return writePreimage{info: info, capped: true}, nil
	}
	hash := sha256.New()
	preview, err := io.ReadAll(io.LimitReader(io.TeeReader(file, hash), vcsPatchBudget+1))
	if err != nil {
		return writePreimage{}, err
	}
	before := writePreimage{info: info, preview: preview, capped: len(preview) > vcsPatchBudget}
	if before.capped {
		before.preview = nil
		if !allowLarge {
			return before, nil
		}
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

func installFile(root *os.Root, name string, content io.Reader, before writePreimage, createParents bool, beforeCommit func() error) error {
	parent := filepath.Dir(name)
	if createParents {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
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
	_, err = io.Copy(file, content)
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
	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			return err
		}
	}
	if before.info == nil {
		return directory.Link(staged, base)
	}
	writable, err := openWorkspaceWriteAccess(directory, base, os.O_WRONLY)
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
