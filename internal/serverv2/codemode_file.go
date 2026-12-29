package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
)

const codeModeFileLimit = 32 << 20

type codeModeFileReply struct {
	Kind         string `json:"kind,omitempty"`
	Size         int64  `json:"size,omitempty"`
	LastModified int64  `json:"lastModified"`
	Data         []byte `json:"data,omitempty"`
	Code         string `json:"code,omitempty"`
	entries      []os.DirEntry
}

type toolReadMode uint8

const (
	toolReadBytes toolReadMode = iota
	toolReadStat
	toolReadContent
)

func (tools *promptTools) runCodeModeFile(ctx context.Context, turn promptExecution, messageID, agent string, call pluginbridge.CodeModeCall, machinePaths bool) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	permission := permissionInput{Agent: &agent, Source: &permissionSource{Type: "tool", MessageID: messageID, ID: call.Key}}
	if call.Name == "glob" {
		return tools.globCodeMode(ctx, turn, call.Input, permission, machinePaths)
	}
	var input struct {
		Path          string `json:"path"`
		Offset        int64  `json:"offset"`
		Length        *int64 `json:"length"`
		Data          []byte `json:"data"`
		CreateParents bool   `json:"createParents"`
	}
	if err := json.Unmarshal(call.Input, &input); err != nil || input.Offset < 0 || input.Length != nil && *input.Length < 0 {
		return nil, shellToolFault("Invalid Code Mode file arguments")
	}
	directory, _ := turn.fileWorkspace()
	path, err := codeModeLocalPath(directory, input.Path, machinePaths)
	if err != nil {
		return nil, err
	}
	switch call.Name {
	case "write", "append":
		if input.Path == "" || len(input.Data) > codeModeFileLimit {
			return nil, shellToolFault("Invalid Code Mode write path or size")
		}
		_, err := tools.putToolFile(ctx, turn, path, string(input.Data), toolWriteOptions{parents: input.CreateParents, append: call.Name == "append"}, permission)
		return codeModeFileResponse(codeModeFileReply{Size: int64(len(input.Data))}, err)
	case "remove":
		err := tools.removeCodeModeFile(ctx, turn, path, permission)
		return codeModeFileResponse(codeModeFileReply{}, err)
	case "stat", "read":
		mode := toolReadBytes
		if call.Name == "stat" {
			mode = toolReadStat
		}
		reply, err := tools.readToolFile(ctx, turn, path, input.Offset, input.Length, mode, permission)
		return codeModeFileResponse(reply, err)
	default:
		return nil, shellToolFault("Unknown Code Mode file operation %q", call.Name)
	}
}

var (
	machineFilePrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{1,62}$`)
	machineRootedPath = regexp.MustCompile(`^(?:[A-Za-z]:[\\/]|\\)`)
)

func codeModeLocalPath(directory, name string, machinePaths bool) (string, error) {
	if prefix, rest, ok := strings.Cut(name, ":"); machinePaths && ok && machineFilePrefix.MatchString(prefix) {
		rooted := filepath.IsAbs(rest) || strings.HasPrefix(rest, "~")
		if prefix == "local" {
			if !rooted {
				return "", shellToolFault("Machine paths are absolute or start with ~/: write local:/… or local:~/…")
			}
			name = rest
		} else if (rooted || machineRootedPath.MatchString(rest)) && !strings.HasPrefix(rest, "//") {
			return "", shellToolFault("No machine named %q.", prefix)
		}
	}
	if name == "~" || strings.HasPrefix(name, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, strings.TrimPrefix(name, "~")), nil
	}
	return resolveLocationPath(directory, name), nil
}

func codeModeFileResponse(response codeModeFileReply, err error) (codeModeFileReply, error) {
	switch {
	case errors.Is(err, syscall.ENOTDIR):
		return codeModeFileReply{Code: "ENOTDIR"}, nil
	case errors.Is(err, syscall.EISDIR):
		return codeModeFileReply{Code: "EISDIR"}, nil
	case errors.Is(err, os.ErrNotExist):
		return codeModeFileReply{Code: "ENOENT"}, nil
	default:
		return response, err
	}
}

func (tools *promptTools) readToolFile(ctx context.Context, turn promptExecution, path string, offset int64, length *int64,
	mode toolReadMode, permission permissionInput,
) (codeModeFileReply, error) {
	directory, project := turn.fileWorkspace()
	requested := resolveLocationPath(directory, path)
	target, err := tools.readToolTarget(ctx, turn.row.ID, directory, project, requested, permission)
	if err != nil {
		return codeModeFileReply{}, err
	}
	root, name, err := openWriteParent(target.resolved)
	if err != nil {
		return codeModeFileReply{}, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil {
		return codeModeFileReply{}, err
	}
	current, err := shellPermissionPath("", requested)
	if err != nil || current != target.resolved || !writeRootUnchanged(root) || info.Mode()&os.ModeSymlink != 0 {
		return codeModeFileReply{}, shellToolFault("The read path changed before approval")
	}
	reply := codeModeFileReply{Size: info.Size(), LastModified: info.ModTime().UnixMilli()}
	switch {
	case info.IsDir():
		if mode == toolReadBytes {
			return reply, syscall.EISDIR
		}
		reply.Kind = "directory"
	case info.Mode().IsRegular():
		reply.Kind = "file"
	default:
		return reply, shellToolFault("%s is not a regular file.", path)
	}
	if mode == toolReadStat {
		return reply, nil
	}
	file, err := openWorkspaceFile(root, name)
	if err != nil {
		return reply, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return reply, err
	}
	if !os.SameFile(info, opened) || !writeRootUnchanged(root) {
		return reply, shellToolFault("The read path changed before approval")
	}
	if reply.Kind == "directory" {
		reply.entries, err = file.ReadDir(-1)
		return reply, err
	}
	if mode == toolReadContent && opened.Size() > maxPromptFileBytes {
		var head [512]byte
		n, err := file.ReadAt(head[:], 0)
		if err != nil && !errors.Is(err, io.EOF) {
			return reply, err
		}
		if readableMediaType(head[:n]) != "" {
			return reply, readMediaTooLarge(path)
		}
	}
	var reader io.Reader = file
	if length != nil {
		reader = io.NewSectionReader(file, min(offset, opened.Size()), *length)
	}
	reply.Data, err = readMediaBytes(reader, path, codeModeFileLimit)
	return reply, err
}

func (tools *promptTools) removeCodeModeFile(ctx context.Context, turn promptExecution, requested string, permission permissionInput) error {
	directory, project := turn.fileWorkspace()
	// Authorize the link and its target, but unlink the name the script
	// opened. An authorized symlink operation must not remove its target.
	target, err := resolveToolFile(directory, project, requested)
	if err != nil {
		return err
	}
	if err := tools.authorizeExternalFiles(ctx, turn.row.ID, target.external, permission.Source, permission.Agent); err != nil {
		return err
	}
	permission.Action, permission.Resources, permission.Save = "edit", target.resources, new([]string{"*"})
	if err := tools.authorizeWrite(ctx, turn.row.ID, permission); err != nil {
		return err
	}

	defer turn.runtime.writer.lockMutations()()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !turn.current() {
		return shellToolFault("The session ended before the removal")
	}
	parent, err := shellPermissionPath("", filepath.Dir(requested))
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	current, err := shellPermissionPath("", requested)
	if err != nil {
		return err
	}
	if current != target.resolved || !writeRootUnchanged(root) {
		return shellToolFault("The removal path changed before approval")
	}
	name := filepath.Base(requested)
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return syscall.EISDIR
	}
	return unlinkWorkspaceFile(root, name)
}
