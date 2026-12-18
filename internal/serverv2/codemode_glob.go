package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

type codeModeGlobEntry struct {
	Path string `json:"path"`
	File bool   `json:"file"`
}

type codeModeGlobReply struct {
	Entries []codeModeGlobEntry `json:"entries"`
	Origin  string              `json:"origin"`
	Root    string              `json:"root"`
	Code    string              `json:"code,omitempty"`
}

func (tools *promptTools) globCodeMode(ctx context.Context, turn promptExecution, raw json.RawMessage, permission permissionInput, machinePaths bool) (codeModeGlobReply, error) {
	var input struct {
		Cwd       string `json:"cwd"`
		Prefix    string `json:"prefix"`
		Exact     bool   `json:"exact"`
		Depth     int    `json:"depth"`
		Hidden    bool   `json:"hidden"`
		AllowMiss bool   `json:"allowMissing"`
	}
	var reply codeModeGlobReply
	if err := json.Unmarshal(raw, &input); err != nil || input.Depth < -1 {
		return reply, shellToolFault("Invalid Code Mode glob arguments")
	}
	workspace, project := turn.fileWorkspace()
	directory := resolveLocationPath(turn.runtime.writer.cwd, turn.directory())
	origin, err := codeModeLocalPath(directory, input.Cwd, machinePaths)
	if err != nil {
		return reply, err
	}
	requested, err := codeModeLocalPath(origin, input.Prefix, machinePaths)
	if err != nil {
		return reply, err
	}
	physicalRequest := workspaceFilePath(directory, workspace, requested)
	target, err := resolveToolFile(project, physicalRequest)
	if err != nil {
		if input.AllowMiss && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
			return reply, nil
		}
		return reply, err
	}
	target.external = globDirectoryScopes(project, physicalRequest, target.resolved)
	for i, resource := range target.resources {
		if filepath.IsAbs(resource) {
			continue
		}
		path, err := filepath.Rel(workspace, filepath.Join(project, resource))
		if err != nil {
			return reply, err
		}
		target.resources[i] = filepath.ToSlash(path)
	}
	if err := tools.authorizeToolRead(ctx, turn.row.ID, target, permission); err != nil {
		return reply, err
	}
	reply.Origin, reply.Root = origin, requested
	if input.Exact {
		info, err := os.Lstat(requested)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return reply, nil
		}
		if err != nil {
			return reply, err
		}
		current, err := shellPermissionPath("", requested)
		if err != nil || current != target.resolved {
			return reply, shellToolFault("The glob path changed before approval")
		}
		reply.Entries = []codeModeGlobEntry{{Path: ".", File: info.Mode().IsRegular()}}
		return reply, nil
	}
	root, err := os.OpenRoot(target.resolved)
	if err != nil {
		if input.AllowMiss && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
			return reply, nil
		}
		result, err := codeModeFileResponse(codeModeFileReply{}, err)
		reply.Code = result.Code
		return reply, err
	}
	defer func() { _ = root.Close() }()
	current, err := shellPermissionPath("", requested)
	if err != nil || current != target.resolved || !writeRootUnchanged(root) {
		return reply, shellToolFault("The glob path changed before approval")
	}
	reply.Entries, err = walkCodeModeGlob(ctx, root, input.Depth, input.Hidden)
	return reply, err
}

func walkCodeModeGlob(ctx context.Context, root *os.Root, depth int, hidden bool) ([]codeModeGlobEntry, error) {
	var entries []codeModeGlobEntry
	size := 0
	err := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if path == "." {
			return nil
		}
		if !hidden && strings.HasPrefix(entry.Name(), ".") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		// Reserve enough space for JSON escaping in the worker frame.
		size += 6*len(path) + 32
		if size > codeModeFileLimit {
			return shellToolFault("The Code Mode glob exceeds its result size limit")
		}
		entries = append(entries, codeModeGlobEntry{Path: path, File: entry.Type().IsRegular()})
		if entry.IsDir() && depth >= 0 && strings.Count(path, "/")+1 >= depth {
			return fs.SkipDir
		}
		return nil
	})
	return entries, err
}

func globDirectoryScopes(project, requested, resolved string) []string {
	var scopes []string
	for _, dir := range []string{requested, resolved} {
		_, inside := containedWorkspacePath(project, dir)
		scope := filepath.ToSlash(filepath.Join(dir, "*"))
		if !inside && !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}
