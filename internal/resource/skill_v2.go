package resource

import (
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rotemmiz/opcode42/internal/config"
)

// V2Skill is keyed by its source ID. Display names can repeat.
type V2Skill struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	Autoinvoke  *bool   `json:"autoinvoke,omitempty"`
	Path        string  `json:"path"`
	Content     string  `json:"content"`
}

// LoadV2Skills overlays configured and compatibility folders on the built-in
// catalog. Observing a directory before reading it covers concurrent edits.
func LoadV2Skills(dir string, entries []config.Entry, builtins []V2Skill, observeDirectory func(string)) []V2Skill {
	skills := append([]V2Skill{}, builtins...)
	positions := make(map[string]int, len(builtins))
	for i, skill := range skills {
		positions[skill.ID] = i
	}
	for _, root := range v2SkillDirectories(dir, entries) {
		for _, path := range v2SkillFiles(root, observeDirectory) {
			skill, ok := readV2Skill(root, path)
			if !ok {
				continue
			}
			if i, ok := positions[skill.ID]; ok {
				skills[i] = skill
			} else {
				positions[skill.ID] = len(skills)
				skills = append(skills, skill)
			}
		}
	}
	return skills
}

func v2SkillDirectories(dir string, entries []config.Entry) []string {
	var roots []string
	for _, root := range externalSkillRoots(dir) {
		roots = append(roots, filepath.Join(root, "skills"))
	}
	for _, entry := range entries {
		if entry.Type == "directory" {
			roots = append(roots, filepath.Join(entry.Path, "skill"), filepath.Join(entry.Path, "skills"))
		}
	}
	// A project .opencode directory can contain resources without a config document.
	if os.Getenv("OPENCODE_DISABLE_PROJECT_CONFIG") == "" {
		for _, directory := range projectConfigDirs(dir) {
			roots = append(roots, filepath.Join(directory, "skill"), filepath.Join(directory, "skills"))
		}
	}
	for _, entry := range entries {
		sources, _ := entry.Info["skills"].([]any)
		for _, source := range sources {
			path, ok := source.(string)
			if !ok || path == "" {
				continue
			}
			if remote, err := url.Parse(path); err == nil && (remote.Scheme == "http" || remote.Scheme == "https") {
				continue
			}
			roots = append(roots, resolveSkillPath(dir, path))
		}
	}
	seen := map[string]bool{}
	return slices.DeleteFunc(roots, func(root string) bool {
		duplicate := seen[root]
		seen[root] = true
		return duplicate
	})
}

func v2SkillFiles(root string, observeDirectory func(string)) []string {
	const maxDepth = 6
	var files []string
	var scan func(string, int)
	scan = func(dir string, depth int) {
		observeDirectory(dir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		manifest := filepath.Join(dir, "SKILL.md")
		if info, err := os.Stat(manifest); err == nil && info.Mode().IsRegular() {
			files = append(files, manifest)
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "venv" || name == "__pycache__" {
				continue
			}
			path := filepath.Join(dir, name)
			mode := entry.Type()
			if mode&os.ModeSymlink != 0 {
				info, err := os.Stat(path)
				if err != nil {
					continue
				}
				mode = info.Mode()
			}
			if mode.IsDir() && depth < maxDepth {
				scan(path, depth+1)
			} else if mode.IsRegular() && depth == 0 && strings.HasSuffix(name, ".md") {
				files = append(files, path)
			}
		}
	}
	scan(root, 0)
	slices.Sort(files)
	return files
}

func readV2Skill(root, path string) (V2Skill, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return V2Skill{}, false
	}
	parent := filepath.Dir(path)
	id := filepath.Base(parent)
	if parent == root && filepath.Base(path) != "SKILL.md" {
		id = strings.TrimSuffix(filepath.Base(path), ".md")
	}
	frontmatter, body := markdownParts(strings.TrimPrefix(string(data), "\ufeff"))
	var fields map[string]any
	if err := yaml.Unmarshal([]byte(frontmatter), &fields); err != nil {
		return V2Skill{}, false
	}
	skill := V2Skill{ID: id, Name: id, Path: path, Content: body}
	if name, present := fields["name"]; present {
		var ok bool
		skill.Name, ok = name.(string)
		if !ok {
			return V2Skill{}, false
		}
	}
	if description, present := fields["description"]; present {
		text, ok := description.(string)
		if !ok {
			return V2Skill{}, false
		}
		skill.Description = &text
	}
	metadata, _ := fields["metadata"].(map[string]any)
	skill.Autoinvoke = skillBoolean(metadata["opencode/autoinvoke"])
	if skill.Autoinvoke == nil {
		if disabled := skillBoolean(fields["disable-model-invocation"]); disabled != nil && *disabled {
			enabled := false
			skill.Autoinvoke = &enabled
		}
	}
	return skill, true
}

func skillBoolean(value any) *bool {
	if text, ok := value.(string); ok {
		value = strings.ToLower(strings.TrimSpace(text))
	}
	var enabled bool
	switch value {
	case true, 1, 1.0, "true", "yes", "on", "1":
		enabled = true
	case false, 0, 0.0, "false", "no", "off", "0":
	default:
		return nil
	}
	return &enabled
}
