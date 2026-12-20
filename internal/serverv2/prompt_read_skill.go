package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rotemmiz/opcode42/internal/mcp"
	"github.com/rotemmiz/opcode42/internal/resource"
)

func (tools *promptTools) readModelSkillPath(ctx context.Context, turn promptExecution, requested string, offset, limit int,
	permission permissionInput,
) ([]json.RawMessage, map[string]any, error) {
	address := strings.TrimRight(strings.TrimPrefix(requested, "skill://"), "/")
	id, file, hasFile := strings.Cut(address, "/")
	missing := shellToolFault("File not found: %s", requested)
	if id == "" || (hasFile && !resource.ValidV2SkillFile(file)) {
		return nil, nil, missing
	}
	writer := turn.runtime.writer
	directory := resolveLocationPath(writer.cwd, turn.directory())
	catalog, err := writer.config.sessionSkills(ctx, directory)
	if err != nil {
		return nil, nil, err
	}
	skill, found := catalog.snapshot.mcp[id]
	if !found || !catalog.allows(id) {
		return nil, nil, missing
	}
	if err := tools.authorizeModelSkill(ctx, turn.row.ID, id, skill.Version(), permission); err != nil {
		return nil, nil, err
	}
	permission.Action, permission.Resources, permission.Save = "read", []string{"skill://" + address}, new([]string{"*"})
	if err := tools.assertModelPermission(ctx, turn.row.ID, permission); err != nil {
		return nil, nil, err
	}

	data, err := writer.config.readMCPSkill(ctx, directory, skill, file)
	var text string
	var truncated bool
	switch {
	case errors.Is(err, mcp.ErrSkillFileNotFound):
		entries := skillDirectoryEntries(skill.Files(), file)
		if len(entries) == 0 {
			return nil, nil, missing
		}
		text, truncated = readDirectoryPage(requested, entries, offset, limit)
	case err != nil:
		return nil, nil, shellToolFault("Unable to read %s: Failed to load %s of skill %s: %v", requested, file, id, err)
	default:
		if mediaType := readableMediaType(data); mediaType != "" {
			return readMediaContent(requested, mediaType, data)
		}
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return nil, nil, promptFault{Type: "unknown", Message: "Cannot read binary file: " + requested}
		}
		text, truncated = readTextPage(requested, string(data), offset, limit)
	}
	content, err := shellTextContent([]string{text})
	return content, map[string]any{"truncated": truncated}, err
}

func skillDirectoryEntries(files []string, dir string) []string {
	prefix := dir
	if prefix != "" {
		prefix += "/"
	}
	children := map[string]struct{}{}
	for _, file := range files {
		rest, inside := strings.CutPrefix(file, prefix)
		if !inside {
			continue
		}
		name, _, directory := strings.Cut(rest, "/")
		if directory {
			name += "/"
		}
		children[name] = struct{}{}
	}
	return slices.Collect(maps.Keys(children))
}
