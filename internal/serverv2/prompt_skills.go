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
	"github.com/rotemmiz/opcode42/internal/mcp"
	"github.com/rotemmiz/opcode42/internal/resource"
)

func (routes *configRoutes) preparePromptSkills(ctx context.Context, directory string, requested []any) *promptFieldError {
	catalog, err := routes.sessionSkills(ctx, directory)
	if err != nil {
		return invalidPromptField("skills", "Unable to load skills")
	}
	seen := make(map[string]bool, len(requested))
	for _, entry := range requested {
		item := entry.(map[string]any)
		reference := item["id"].(string)
		skill, invalid := routes.resolveSessionSkill(ctx, directory, &catalog, reference)
		if invalid != nil {
			return invalid
		}
		if skill.ID == "" {
			return invalidPromptField("skills", "Skill not found: "+reference)
		}
		id := skill.ID
		item["id"] = id
		item["name"] = skill.Name
		if seen[reference] {
			continue
		}
		seen[id] = true
		text, invalid := routes.sessionSkillText(ctx, directory, skill)
		if invalid != nil {
			return invalid
		}
		item["text"] = text
	}
	return nil
}

type resolvedSessionSkill struct {
	resource.V2Skill
	remote mcp.Skill
}

type sessionSkillCatalog struct {
	scope      *configLocation
	snapshot   *skillSnapshot
	policies   []permissionRule
	mcpEnabled bool
}

func (catalog sessionSkillCatalog) allows(id string) bool {
	return permissionRuleEffect(catalog.policies, "skill.use", id) != permissionDeny
}

func (routes *configRoutes) sessionSkills(ctx context.Context, directory string) (sessionSkillCatalog, error) {
	scope, err := routes.location(directory)
	if err != nil {
		return sessionSkillCatalog{}, err
	}
	snapshot, err := routes.promptSkillSnapshot(ctx, directory, scope)
	if err != nil {
		return sessionSkillCatalog{}, err
	}
	documents := config.EntryDocuments(*scope.entries.Load())
	permission, err := loadPermissionConfig(documents)
	return sessionSkillCatalog{scope, snapshot, permission.policies, mcpSkillFlag(documents)}, err
}

func (routes *configRoutes) resolveSessionSkill(ctx context.Context, directory string, catalog *sessionSkillCatalog, reference string) (resolvedSessionSkill, *promptFieldError) {
	skill, found := catalog.snapshot.skill(reference)
	remote := catalog.snapshot.mcp[reference]
	if !found && catalog.mcpEnabled {
		var invalid *promptFieldError
		remote, invalid = routes.resolvePromptSkillURI(ctx, directory, reference, catalog.allows)
		if invalid != nil {
			return resolvedSessionSkill{}, invalid
		}
		if remote.ID != "" {
			if !catalog.snapshot.hasMCPSkill(remote) {
				routes.refreshSkillSnapshot(directory)
				catalog.snapshot = catalog.scope.skills.Load()
			}
			if catalog.snapshot.hasMCPSkill(remote) {
				skill, found = catalog.snapshot.skill(remote.ID)
			}
		}
	}
	if !found || !catalog.allows(skill.ID) {
		return resolvedSessionSkill{}, nil
	}
	return resolvedSessionSkill{skill, remote}, nil
}

func (routes *configRoutes) sessionSkillText(ctx context.Context, directory string, skill resolvedSessionSkill) (string, *promptFieldError) {
	content, invalid := routes.skillInstructions(ctx, directory, skill.V2Skill, skill.remote)
	if invalid != nil {
		return "", invalid
	}
	skill.Content = content
	var files []string
	if skill.remote.ID != "" {
		for _, file := range skill.remote.Files() {
			if file != "SKILL.md" {
				files = append(files, "skill://"+skill.ID+"/"+file)
			}
		}
	}
	return promptSkillText(ctx, skill.V2Skill, files), nil
}

func (routes *configRoutes) skillInstructions(ctx context.Context, directory string, skill resource.V2Skill, remote mcp.Skill) (string, *promptFieldError) {
	if remote.ID == "" {
		return skill.Content, nil
	}
	data, err := routes.readMCPSkill(ctx, directory, remote, "SKILL.md")
	if err != nil {
		return "", promptSkillLoadError(skill.ID, fmt.Sprintf("Failed to load SKILL.md of skill %s: %s", skill.ID, err))
	}
	return fmt.Sprintf("This skill comes from MCP server %q, not from this machine.\n\n%s", remote.ServerName(), data), nil
}

func (routes *configRoutes) resolvePromptSkillURI(ctx context.Context, directory, reference string, allowed func(string) bool) (mcp.Skill, *promptFieldError) {
	server, uri, explicit := mcp.ParseSkillAddress(reference)
	if !explicit {
		return mcp.Skill{}, nil
	}
	skill, err := routes.runtime.confirmSkill(ctx, directory, server, uri, allowed)
	if err != nil {
		return mcp.Skill{}, promptSkillLoadError(reference, fmt.Sprintf("MCP server %q did not confirm %s: %s", server, uri, err))
	}
	return skill, nil
}

func promptSkillLoadError(id, message string) *promptFieldError {
	return &promptFieldError{
		apiError: apiError{Tag: "SkillLoadError", Message: message},
		Skill:    id,
		status:   http.StatusBadGateway,
	}
}

// A session resolves attachments against the first complete catalog. The
// background watcher and the request share the same in-flight source loads.
func (routes *configRoutes) promptSkillSnapshot(ctx context.Context, directory string, scope *configLocation) (*skillSnapshot, error) {
	snapshot, err := routes.activateSkills(directory, scope)
	if err != nil {
		return nil, err
	}
	fromPlugin := ctx.Value(pluginPromptContextKey{}) != nil
	for {
		ready := routes.plugins.readiness(directory)
		if snapshot.initialized && (fromPlugin || (len(snapshot.pending) == 0 && snapshot.pluginReady == ready)) {
			return snapshot, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if fromPlugin {
			// Setup and transform callbacks can call session.prompt themselves.
			if !scope.reload.TryLock() {
				return snapshot, nil
			}
		} else {
			if ready != nil && ready != snapshot.pluginReady {
				select {
				case <-ready:
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-scope.ctx.Done():
					return nil, scope.ctx.Err()
				}
			}
			for _, ready := range snapshot.pending {
				select {
				case <-ready:
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-scope.ctx.Done():
					return nil, scope.ctx.Err()
				}
			}
			scope.reload.Lock()
		}
		if err := scope.ctx.Err(); err != nil {
			scope.reload.Unlock()
			return nil, err
		}
		if scope.skills.Load() == snapshot {
			routes.reloadSkills(directory, scope, *scope.entries.Load())
		}
		snapshot = scope.skills.Load()
		scope.reload.Unlock()
	}
}

func promptSkillText(ctx context.Context, skill resource.V2Skill, files []string) string {
	directory := promptSkillDirectory(skill)
	if !strings.HasPrefix(skill.Path, "skill://") && filepath.Base(skill.Path) == "SKILL.md" {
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

func promptSkillDirectory(skill resource.V2Skill) string {
	if strings.HasPrefix(skill.Path, "skill://") {
		return "skill://" + skill.ID
	}
	return filepath.Dir(skill.Path)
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
