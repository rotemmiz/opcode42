package serverv2

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/resource"
)

func (routes *configRoutes) preparePromptSkills(ctx context.Context, directory string, requested []any) *promptFieldError {
	scope, err := routes.location(directory)
	if err != nil {
		return invalidPromptField("skills", "Unable to load skills")
	}
	snapshot, err := routes.promptSkillSnapshot(directory, scope)
	if err != nil {
		return invalidPromptField("skills", "Unable to load skills")
	}
	permission, err := loadPermissionConfig(config.EntryDocuments(*scope.entries.Load()))
	if err != nil {
		return invalidPromptField("skills", "Unable to load skills")
	}
	seen := make(map[string]bool, len(requested))
	for _, entry := range requested {
		item := entry.(map[string]any)
		id := item["id"].(string)
		index := slices.IndexFunc(snapshot.rows, func(skill resource.V2Skill) bool { return skill.ID == id })
		if index < 0 || permissionRuleEffect(permission.policies, "skill.use", id) == permissionDeny {
			return invalidPromptField("skills", "Skill not found: "+id)
		}
		skill := snapshot.rows[index]
		item["name"] = skill.Name
		if seen[id] {
			continue
		}
		seen[id] = true
		var files []string
		if remote, ok := snapshot.mcp[id]; ok {
			data, err := routes.readMCPSkill(ctx, directory, remote, "SKILL.md")
			if err != nil {
				return &promptFieldError{
					apiError: apiError{Tag: "SkillLoadError", Message: fmt.Sprintf("Failed to load SKILL.md of skill %s: %s", id, err)},
					Skill:    id,
					status:   http.StatusBadGateway,
				}
			}
			skill.Content = fmt.Sprintf("This skill comes from MCP server %q, not from this machine.\n\n%s", remote.ServerName(), data)
			for _, file := range remote.Files() {
				if file != "SKILL.md" {
					files = append(files, "skill://"+id+"/"+file)
				}
			}
		}
		item["text"] = promptSkillText(ctx, skill, files)
	}
	return nil
}

// Catalog reads can return before discovery starts. A first prompt still
// needs the skills that are already available in its workspace.
func (routes *configRoutes) promptSkillSnapshot(directory string, scope *configLocation) (*skillSnapshot, error) {
	snapshot, err := routes.activateSkills(directory, scope)
	if err != nil || snapshot.ready {
		return snapshot, err
	}
	scope.reload.Lock()
	defer scope.reload.Unlock()
	if err := scope.ctx.Err(); err != nil {
		return nil, err
	}
	if scope.skillLayers == nil {
		routes.reloadSkills(directory, scope, *scope.entries.Load())
	}
	return scope.skills.Load(), nil
}

func promptSkillText(ctx context.Context, skill resource.V2Skill, files []string) string {
	directory := filepath.Dir(skill.Path)
	if strings.HasPrefix(skill.Path, "skill://") {
		directory = "skill://" + skill.ID
	} else if filepath.Base(skill.Path) == "SKILL.md" {
		files = promptSkillFiles(ctx, directory)
	}
	lines := []string{
		`<skill_content name="` + skill.Name + `">`, "# Skill: " + skill.Name, "",
		strings.TrimSpace(skill.Content), "",
		"Base directory for this skill: " + directory,
		"Relative paths in this skill (e.g., scripts/, reference/) are relative to this base directory.",
		"Note: file list is sampled.", "", "<skill_files>",
	}
	for _, file := range files[:min(10, len(files))] {
		lines = append(lines, "<file>"+file+"</file>")
	}
	return strings.Join(append(lines, "</skill_files>", "</skill_content>"), "\n")
}

func promptSkillFiles(ctx context.Context, directory string) []string {
	var files []string
	_ = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || path == directory {
			return nil
		}
		switch entry.Name() {
		case "node_modules", ".git", ".venv", "venv", "__pycache__":
			if entry.IsDir() {
				return fs.SkipDir
			}
		case "SKILL.md":
			return nil
		}
		if entry.Type().IsRegular() {
			files = append(files, path)
		}
		return nil
	})
	slices.Sort(files)
	return files
}
