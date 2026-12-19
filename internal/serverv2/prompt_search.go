package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"syscall"
	"time"
)

const (
	searchDefaultLimit = 100
	searchTimeout      = 30 * time.Second
)

func isSearchTool(name string) bool { return name == grepToolName || name == globToolName }

func decodeSearchInput(action string, raw json.RawMessage, input any) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil {
		return nil, shellToolFault("Invalid %s arguments: %v", action, err)
	}
	var metadata map[string]any
	if err := json.Unmarshal(raw, &metadata); err != nil || metadata == nil {
		return nil, shellToolFault("Invalid %s arguments", action)
	}
	for name, value := range metadata {
		if value == nil {
			return nil, shellToolFault("Invalid %s argument: %s cannot be null", action, name)
		}
	}
	return metadata, nil
}

func searchSettings(turn promptExecution) (maxBytes int, machines bool) {
	_, maxBytes = toolOutputLimits(turn)
	if scope := turn.referenceScope; scope != nil {
		if entries := scope.entries.Load(); entries != nil {
			machines = experimentalFlag(*entries, "machines")
		}
	}
	return maxBytes, machines
}

type promptSearchTarget struct {
	requested string
	resolved  string
	info      os.FileInfo
}

func (target promptSearchTarget) unchanged() bool {
	path, err := shellPermissionPath("", target.requested)
	if err != nil || path != target.resolved {
		return false
	}
	current, err := os.Stat(path)
	return err == nil && os.SameFile(target.info, current)
}

func (tools *promptTools) authorizeSearch(ctx context.Context, turn promptExecution, name string, machines bool,
	permission permissionInput, failed error,
) (promptSearchTarget, error) {
	var target promptSearchTarget
	workspace, project := turn.fileWorkspace()
	directory := resolveLocationPath(turn.runtime.writer.cwd, turn.directory())
	requested, err := codeModeLocalPath(directory, name, machines)
	if err != nil {
		return target, err
	}
	physical := workspaceFilePath(directory, workspace, requested)
	file, err := resolveToolFile(workspace, project, physical)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return target, shellToolFault("Search path does not exist: %s", name)
	}
	if err != nil {
		return target, failed
	}
	info, statErr := os.Stat(file.resolved)
	external := file.external
	if permission.Action == globToolName || statErr == nil && info.IsDir() {
		external = globDirectoryScopes(project, physical, file.resolved)
	}
	if len(external) != 0 {
		if err := tools.authorizePromptTool(ctx, turn.row.ID, permissionInput{
			Action: "external_directory", Resources: external, Save: &external, Source: permission.Source, Agent: permission.Agent,
		}); err != nil {
			return target, err
		}
	}
	if err := tools.authorizePromptTool(ctx, turn.row.ID, permission); err != nil {
		return target, err
	}
	if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ENOTDIR) {
		return target, shellToolFault("Search path does not exist: %s", name)
	}
	if statErr != nil {
		return target, failed
	}
	return promptSearchTarget{requested: requested, resolved: file.resolved, info: info}, nil
}

func searchTimeoutFault() error {
	return shellToolFault("Search timed out after %d seconds. Consider using a more specific path or pattern.", int(searchTimeout/time.Second))
}
