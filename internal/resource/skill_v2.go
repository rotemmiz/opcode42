package resource

import (
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/worktree"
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

// V2SkillSource is one configured search folder or HTTP source.
type V2SkillSource struct {
	Target string
	Remote bool
}

// LoadV2Skills reads the discovered folders in registration order.
// Observing a directory before reading it covers concurrent edits.
func LoadV2Skills(roots []string, observeDirectory func(string)) []V2Skill {
	var skills []V2Skill
	for _, root := range roots {
		for _, path := range v2SkillFiles(root, observeDirectory) {
			if skill, ok := readV2Skill(root, path); ok {
				skills = append(skills, skill)
			}
		}
	}
	return skills
}

// MergeV2Skills replaces repeated IDs while preserving their first position.
func MergeV2Skills(layers ...[]V2Skill) []V2Skill {
	skills := []V2Skill{}
	positions := map[string]int{}
	for _, layer := range layers {
		for _, skill := range layer {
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

// V2SkillSources preserves source precedence across local folders and URLs.
func V2SkillSources(dir string, entries []config.Entry) []V2SkillSource {
	var sources []V2SkillSource
	addDirectory := func(directory string) {
		sources = append(sources, V2SkillSource{Target: directory})
	}
	for _, root := range externalSkillRoots(dir) {
		addDirectory(filepath.Join(root, "skills"))
	}
	for _, entry := range entries {
		if entry.Type == "directory" {
			addDirectory(filepath.Join(entry.Path, "skill"))
			addDirectory(filepath.Join(entry.Path, "skills"))
		}
	}
	// A project .opencode directory can contain resources without a config document.
	if os.Getenv("OPENCODE_DISABLE_PROJECT_CONFIG") == "" && dir != "" {
		hasWorktree := worktree.Root(dir) != "/"
		local := filepath.Join(dir, ".opencode")
		for _, directory := range projectConfigDirs(dir) {
			// Like the config watcher, avoid watching unrelated ancestor
			// directories when a non-Git location falls back to the filesystem root.
			if !hasWorktree && directory != local && !isDir(directory) {
				continue
			}
			addDirectory(filepath.Join(directory, "skill"))
			addDirectory(filepath.Join(directory, "skills"))
		}
	}
	for _, entry := range entries {
		configured, _ := entry.Info["skills"].([]any)
		for _, source := range configured {
			path, ok := source.(string)
			if !ok || path == "" {
				continue
			}
			if remote, err := url.Parse(path); err == nil && remote.Host != "" &&
				(remote.Scheme == "http" || remote.Scheme == "https") {
				sources = append(sources, V2SkillSource{Target: path, Remote: true})
				continue
			}
			addDirectory(resolveSkillPath(dir, path))
		}
	}
	seen := map[V2SkillSource]bool{}
	return slices.DeleteFunc(sources, func(source V2SkillSource) bool {
		duplicate := seen[source]
		seen[source] = true
		return duplicate
	})
}

// externalSkillRoots returns the existing .claude/.agents dirs to scan for
// `skills/**/SKILL.md`: the global ~/.claude and ~/.agents, then each found-up
// the project tree from dir to the worktree root (skill/index.ts:185-201).
func externalSkillRoots(dir string) []string {
	names := []string{".claude", ".agents"}
	var roots []string
	if home, err := os.UserHomeDir(); err == nil {
		for _, n := range names {
			if p := filepath.Join(home, n); isDir(p) {
				roots = append(roots, p)
			}
		}
	}
	if dir != "" {
		ancs := ancestors(worktree.Root(dir), dir)
		for i := len(ancs) - 1; i >= 0; i-- { // nearest first
			for _, n := range names {
				if p := filepath.Join(ancs[i], n); isDir(p) {
					roots = append(roots, p)
				}
			}
		}
	}
	return roots
}

func resolveSkillPath(dir, path string) string {
	if relative, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, relative)
		}
	}
	if !filepath.IsAbs(path) {
		return filepath.Join(dir, path)
	}
	return path
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// ValidV2SkillFile accepts relative skill file paths and their percent-encoded segments.
func ValidV2SkillFile(path string) bool {
	if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\?#\x00") {
		return false
	}
	if address, err := url.Parse(path); err != nil || address.IsAbs() {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || !validSkillSegment(decoded) {
			return false
		}
	}
	return true
}

func validSkillSegment(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "/\\\x00")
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
	fields, body, err := ParseV2SkillMarkdown(string(data))
	if err != nil {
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

// ParseV2SkillMarkdown decodes manifest frontmatter and preserves the body bytes.
func ParseV2SkillMarkdown(markdown string) (map[string]any, string, error) {
	frontmatter, body := markdownParts(strings.TrimPrefix(markdown, "\ufeff"))
	var fields map[string]any
	err := yaml.Unmarshal([]byte(frontmatter), &fields)
	return fields, body, err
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
