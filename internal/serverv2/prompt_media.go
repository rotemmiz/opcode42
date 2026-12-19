package serverv2

import (
	"context"
	"io"
	"os"
)

func (tools *promptTools) readMediaFile(ctx context.Context, sessionID, directory, project, path, kind string,
	limit int64, permission permissionInput,
) ([]byte, error) {
	requested := resolveLocationPath(directory, path)
	source, err := tools.readToolTarget(ctx, sessionID, directory, project, requested, permission)
	if err != nil {
		return nil, err
	}
	current, err := shellPermissionPath("", requested)
	if err != nil || current != source.resolved {
		return nil, shellToolFault("The %s input path changed before approval", kind)
	}
	root, name, err := openWriteParent(source.resolved)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, shellToolFault("%s is not a regular file.", path)
	}
	if before.Size() > limit {
		return nil, shellToolFault("%s is larger than %d MiB.", path, limit>>20)
	}
	file, err := openWorkspaceFile(root, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, opened) || !writeRootUnchanged(root) {
		return nil, shellToolFault("The %s input path changed before approval", kind)
	}
	return readMediaBytes(file, path, limit)
}

func (tools *promptTools) readToolTarget(ctx context.Context, sessionID, directory, project, requested string, permission permissionInput) (toolFileTarget, error) {
	source, err := resolveToolFile(directory, project, requested)
	if err != nil {
		return source, err
	}
	return source, tools.authorizeToolRead(ctx, sessionID, source, permission)
}

func (tools *promptTools) authorizeToolRead(ctx context.Context, sessionID string, source toolFileTarget, permission permissionInput) error {
	if len(source.external) > 0 {
		external := permissionInput{Action: "external_directory", Resources: source.external, Save: &source.external,
			Source: permission.Source, Agent: permission.Agent}
		if err := tools.authorizePromptTool(ctx, sessionID, external); err != nil {
			return err
		}
	}
	permission.Action, permission.Resources, permission.Save = "read", source.resources, &source.resources
	return tools.authorizePromptTool(ctx, sessionID, permission)
}

func readMediaBytes(reader io.Reader, path string, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, shellToolFault("%s is larger than %d MiB.", path, limit>>20)
	}
	return data, nil
}
