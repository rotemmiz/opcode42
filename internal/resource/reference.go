package resource

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/rotemmiz/opcode42/internal/config"
)

// ReferenceSource is the local directory or Git repository registered for an alias.
type ReferenceSource struct {
	Type        string  `json:"type"`
	Path        string  `json:"path,omitempty"`
	Repository  string  `json:"repository,omitempty"`
	Branch      *string `json:"branch,omitempty"`
	Description *string `json:"description,omitempty"`
	Hidden      *bool   `json:"hidden,omitempty"`
}

// NamedReference is the declaration passed through config and plugin editors.
type NamedReference struct {
	Name   string          `json:"name"`
	Source ReferenceSource `json:"source"`
}

// Reference exposes the resolved path and display metadata for a declaration.
type Reference struct {
	Name        string          `json:"name"`
	Path        string          `json:"path"`
	Description *string         `json:"description,omitempty"`
	Hidden      *bool           `json:"hidden,omitempty"`
	Source      ReferenceSource `json:"source"`
}

// ApplyConfigReferences applies document precedence after the plugin transforms.
func ApplyConfigReferences(directory string, entries []config.Entry, sources []NamedReference) []NamedReference {
	home, _ := os.UserHomeDir()
	result := slices.Clone(sources)
	indices := make(map[string]int, len(sources))
	for i, source := range sources {
		indices[source.Name] = i
	}
	for _, entry := range entries {
		settings, _ := entry.Info["references"].(map[string]any)
		base := directory
		if entry.Path != "" {
			base = filepath.Dir(entry.Path)
		}
		names := entry.ReferenceNames
		if names == nil {
			names = slices.Sorted(maps.Keys(settings))
		}
		for _, name := range names {
			if !validReferenceName(name) {
				continue
			}
			source, ok := configReferenceSource(settings[name], base, home)
			if !ok {
				continue
			}
			item := NamedReference{Name: name, Source: source}
			if i, found := indices[name]; found {
				result[i] = item
			} else {
				indices[name] = len(result)
				result = append(result, item)
			}
		}
	}
	return result
}

func validReferenceName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "/`,") && !strings.ContainsFunc(name, unicode.IsSpace)
}

func configReferenceSource(value any, base, home string) (ReferenceSource, bool) {
	var source ReferenceSource
	switch entry := value.(type) {
	case string:
		if strings.HasPrefix(entry, ".") || strings.HasPrefix(entry, "/") || strings.HasPrefix(entry, "~") {
			source.Type, source.Path = "local", entry
		} else {
			source.Type, source.Repository = "git", entry
		}
	case map[string]any:
		if path, ok := entry["path"].(string); ok {
			source.Type, source.Path = "local", path
		} else if repository, ok := entry["repository"].(string); ok {
			source.Type, source.Repository = "git", repository
		} else {
			return ReferenceSource{}, false
		}
		if value, ok := entry["branch"].(string); ok && source.Type == "git" {
			source.Branch = &value
		}
		if value, ok := entry["description"].(string); ok {
			source.Description = &value
		}
		if value, ok := entry["hidden"].(bool); ok {
			source.Hidden = &value
		}
	default:
		return ReferenceSource{}, false
	}
	if source.Type == "local" && !filepath.IsAbs(source.Path) {
		if tail, ok := strings.CutPrefix(source.Path, "~/"); ok {
			source.Path = filepath.Join(home, tail)
		} else {
			source.Path = filepath.Join(base, source.Path)
		}
	}
	return source, true
}

// ResolveReferences formats the public catalog and identifies the Git checkouts it needs.
func ResolveReferences(sources []NamedReference, cache string) ([]Reference, []ReferenceRepository) {
	rows := make([]Reference, 0, len(sources))
	var repositories []ReferenceRepository
	for _, entry := range sources {
		source := entry.Source
		item := Reference{Name: entry.Name, Description: source.Description, Hidden: source.Hidden}
		source.Description, source.Hidden = nil, nil
		switch source.Type {
		case "local":
			if !filepath.IsAbs(source.Path) {
				continue
			}
			item.Path = source.Path
		case "git":
			branch := ""
			if source.Branch != nil {
				branch = *source.Branch
			}
			repository, ok := parseReferenceRepository(source.Repository, branch)
			if !ok {
				continue
			}
			item.Path = filepath.Join(cache, repository.key)
			repositories = append(repositories, repository)
		default:
			continue
		}
		item.Source = source
		rows = append(rows, item)
	}
	return rows, repositories
}
