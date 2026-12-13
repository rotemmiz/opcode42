package config

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/tailscale/hujson"

	"github.com/rotemmiz/opcode42/internal/worktree"
)

// schemaURL is opencode's config $schema, seeded as a default so editor
// completion works (config.ts:447-453). Opcode42 injects it on read rather than
// writing files.
const schemaURL = "https://opencode.ai/config.json"

// deprecatedKeys are the legacy TUI keys silently stripped from any loaded
// config layer (config.ts:64-71).
var deprecatedKeys = []string{"theme", "keybinds", "tui"}

// Load assembles the opencode-format config for a resolved directory, in
// opencode's layer order (config.ts:443-476,596-674), deep-merging each layer
// (last wins) with the one exception that "instructions" arrays are
// concatenated and de-duplicated (config.ts:55-61). The result is then
// post-processed to match what opencode's GET /config returns: $schema,
// username, and empty agent/command/mode/plugin defaults are injected.
//
// dir is the symlink-resolved request directory (see internal/worktree.Resolve).
func Load(dir string) (map[string]any, error) {
	documents, err := LoadDocuments(dir)
	if err != nil {
		return nil, err
	}
	return MergeDocuments(documents), nil
}

// MergeDocuments combines a loaded set of config documents in precedence order.
func MergeDocuments(documents []map[string]any) map[string]any {
	result := map[string]any{}
	for _, document := range documents {
		mergeInto(result, document)
	}
	postProcess(result)
	return result
}

// LoadDocuments reads the config layers in precedence order. Native permission
// and policy rules need the original layers because their arrays are composed
// across documents instead of being replaced by the last document.
func LoadDocuments(dir string) ([]map[string]any, error) {
	entries, err := loadEntries(dir, false)
	if err != nil {
		return nil, err
	}
	var documents []map[string]any
	for _, entry := range entries {
		documents = append(documents, entry.Info)
	}
	return documents, nil
}

// Entry is a configuration document or directory in its load order.
type Entry struct {
	Type           string         `json:"type"`
	Path           string         `json:"path,omitempty"`
	Info           map[string]any `json:"info,omitzero"`
	ReferenceNames []string       `json:"-"`
}

// LoadEntries includes the directory entries used for resource discovery.
func LoadEntries(dir string) ([]Entry, error) {
	return loadEntries(dir, true)
}

// LoadV2 merges native configuration documents in V2 precedence order.
func LoadV2(dir string) (map[string]any, error) {
	documents, err := LoadV2Documents(dir)
	if err != nil {
		return nil, err
	}
	return MergeDocuments(documents), nil
}

// LoadV2Documents loads the separate documents used by native policy consumers.
func LoadV2Documents(dir string) ([]map[string]any, error) {
	entries, err := LoadEntries(dir)
	if err != nil {
		return nil, err
	}
	return EntryDocuments(entries), nil
}

// EntryDocuments extracts the documents from a V2 location's configuration.
func EntryDocuments(entries []Entry) []map[string]any {
	var documents []map[string]any
	for _, entry := range entries {
		if entry.Type == "document" {
			documents = append(documents, entry.Info)
		}
	}
	return documents
}

func loadEntries(dir string, includeDirs bool) ([]Entry, error) {
	entries := []Entry{}
	load := func(path string) error {
		entry, err := readDocument(path)
		if entry.Info != nil {
			entries = append(entries, entry)
		}
		return err
	}

	// 1. Global layer: ~/.config/opencode/{config.json,opencode.json,opencode.jsonc}.
	cfgHome := configHome()
	names := []string{"config.json", "opencode.json", "opencode.jsonc"}
	if includeDirs {
		cfgHome = GlobalConfigDir()
		names = names[1:]
	}
	for _, name := range names {
		if err := load(filepath.Join(cfgHome, name)); err != nil {
			return nil, err
		}
	}
	if includeDirs {
		entries = append(entries, Entry{Type: "directory", Path: cfgHome})
	}

	// 2. OPENCODE_CONFIG: a single named file loaded after the global layer.
	if p := os.Getenv("OPENCODE_CONFIG"); p != "" {
		if err := load(p); err != nil {
			return nil, err
		}
	}

	// 3. Project layer: opencode.json[c] walked from the worktree down to the
	//    directory (parent-most first so the child wins), unless disabled.
	if os.Getenv("OPENCODE_DISABLE_PROJECT_CONFIG") == "" && dir != "" {
		for _, p := range projectConfigFiles(dir) {
			if err := load(p); err != nil {
				return nil, err
			}
			if includeDirs && filepath.Base(p) == "opencode.jsonc" {
				discovery := filepath.Join(filepath.Dir(p), ".opencode")
				if info, err := os.Stat(discovery); err == nil && info.IsDir() {
					entries = append(entries, Entry{Type: "directory", Path: discovery})
				}
			}
		}
	}

	// 4. OPENCODE_CONFIG_DIR: an extra config directory.
	if d := os.Getenv("OPENCODE_CONFIG_DIR"); !includeDirs && d != "" {
		for _, name := range []string{"opencode.json", "opencode.jsonc"} {
			if err := load(filepath.Join(d, name)); err != nil {
				return nil, err
			}
		}
	}

	// 5. OPENCODE_CONFIG_CONTENT: a raw JSONC string, highest priority.
	if content := os.Getenv("OPENCODE_CONFIG_CONTENT"); content != "" {
		entry, err := parseJSONC([]byte(content), "OPENCODE_CONFIG_CONTENT")
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// GlobalConfigDir returns the V2 global configuration location.
func GlobalConfigDir() string {
	if dir := os.Getenv("OPENCODE_CONFIG_DIR"); dir != "" {
		return dir
	}
	return configHome()
}

// InputFiles returns the source paths, including optional files that can be
// created after a V2 location has loaded its configuration.
func InputFiles(directory string) []string {
	global := GlobalConfigDir()
	files := []string{filepath.Join(global, "opencode.jsonc"), filepath.Join(global, "opencode.json")}
	if explicit := os.Getenv("OPENCODE_CONFIG"); explicit != "" {
		files = append(files, explicit)
	}
	if os.Getenv("OPENCODE_DISABLE_PROJECT_CONFIG") == "" && directory != "" {
		hasWorktree := worktree.Root(directory) != "/"
		for _, path := range projectConfigFiles(directory) {
			// A non-repository location can read ancestor documents up to
			// the filesystem root. Only watch ancestors with a document.
			if !hasWorktree && filepath.Dir(path) != directory {
				if _, err := os.Stat(path); err != nil {
					continue
				}
			}
			files = append(files, path)
		}
	}
	return files
}

// configHome returns ~/.config/opencode, honoring XDG_CONFIG_HOME. opencode uses
// this path on every platform (not the OS-specific app-data dir).
func configHome() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".config", "opencode")
	}
	return filepath.Join(home, ".config", "opencode")
}

// projectConfigFiles lists opencode.json / opencode.jsonc from the worktree root
// down to dir, parent-most first (so the deepest, most-specific file is merged
// last and wins). Mirrors config/paths.ts:10-21.
func projectConfigFiles(dir string) []string {
	root := worktree.Root(dir)

	// Collect ancestors from dir up to (and including) root.
	var chain []string
	cur := dir
	for {
		chain = append(chain, cur)
		if cur == root || cur == "/" {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	// Reverse to parent-most first, then list json before jsonc at each level.
	var files []string
	for i := len(chain) - 1; i >= 0; i-- {
		files = append(files,
			filepath.Join(chain[i], "opencode.json"),
			filepath.Join(chain[i], "opencode.jsonc"),
		)
	}
	return files
}

// readDocument returns an empty entry for a missing config file.
func readDocument(path string) (Entry, error) {
	data, err := readConfigBytes(path)
	if os.IsNotExist(err) {
		return Entry{}, nil
	}
	if err != nil {
		return Entry{}, fmt.Errorf("read config %s: %w", path, err)
	}
	entry, err := parseJSONC(data, path)
	entry.Path = path
	return entry, err
}

func readConfigBytes(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("configuration is not a regular file: %s", path)
	}
	return os.ReadFile(path)
}

// parseJSONC standardizes a JSONC document (strips comments and trailing commas)
// and decodes it into a map, dropping deprecated TUI keys.
func parseJSONC(data []byte, source string) (Entry, error) {
	document, err := hujson.Parse(data)
	if err != nil {
		return Entry{}, fmt.Errorf("parse config %s: %w", source, err)
	}
	document.Standardize()
	entry := Entry{Type: "document"}
	if err := json.Unmarshal(document.Pack(), &entry.Info); err != nil {
		return Entry{}, fmt.Errorf("decode config %s: %w", source, err)
	}
	for _, k := range deprecatedKeys {
		delete(entry.Info, k)
	}
	if references := document.Find("/references"); references != nil {
		if object, ok := references.Value.(*hujson.Object); ok {
			for _, member := range object.Members {
				entry.ReferenceNames = append(entry.ReferenceNames, member.Name.Value.(hujson.Literal).String())
			}
			// JavaScript enumerates integer property names first and retains the
			// declaration order for the remaining keys.
			slices.SortStableFunc(entry.ReferenceNames, func(a, b string) int {
				return cmp.Compare(configPropertyIndex(a), configPropertyIndex(b))
			})
		}
	}
	return entry, nil
}

func configPropertyIndex(name string) uint64 {
	const notIndex = 1<<32 - 1
	index, err := strconv.ParseUint(name, 10, 32)
	if err != nil || name != strconv.FormatUint(index, 10) {
		return notIndex
	}
	return index
}

// mergeInto deep-merges src into dst (last wins), concatenating and
// de-duplicating the "instructions" array (config.ts:55-61).
func mergeInto(dst, src map[string]any) {
	for k, sv := range src {
		if k == "instructions" {
			dst[k] = concatInstructions(dst[k], sv)
			continue
		}
		if sm, ok := sv.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				mergeInto(dm, sm)
				continue
			}
		}
		dst[k] = sv
	}
}

// concatInstructions appends src instruction strings to dst's, preserving order
// and dropping exact duplicates.
func concatInstructions(dst, src any) []any {
	seen := map[string]bool{}
	var out []any
	add := func(list any) {
		items, ok := list.([]any)
		if !ok {
			return
		}
		for _, it := range items {
			s, ok := it.(string)
			if ok && seen[s] {
				continue
			}
			if ok {
				seen[s] = true
			}
			out = append(out, it)
		}
	}
	add(dst)
	add(src)
	return out
}

// postProcess injects the fields opencode's config service adds before
// returning GET /config: $schema default, the OS username (config.ts:765-770),
// and empty agent/command/mode/plugin containers.
func postProcess(cfg map[string]any) {
	if _, ok := cfg["$schema"]; !ok {
		cfg["$schema"] = schemaURL
	}
	if _, ok := cfg["username"]; !ok {
		cfg["username"] = systemUsername()
	}
	for _, k := range []string{"agent", "command", "mode"} {
		if _, ok := cfg[k]; !ok {
			cfg[k] = map[string]any{}
		}
	}
	if _, ok := cfg["plugin"]; !ok {
		cfg["plugin"] = []any{}
	}
}

// ServerSettings is the typed view of the config "server" block
// (config.ts ServerConfig). Pointer fields distinguish "unset" from a zero
// value so the caller can apply config-over-flag precedence.
type ServerSettings struct {
	Port       *int     `json:"port,omitempty"`
	Hostname   *string  `json:"hostname,omitempty"`
	MDNS       *bool    `json:"mdns,omitempty"`
	MDNSDomain *string  `json:"mdnsDomain,omitempty"`
	CORS       []string `json:"cors,omitempty"`
}

// Server extracts the server settings from a loaded config map.
func Server(cfg map[string]any) ServerSettings {
	var out ServerSettings
	raw, ok := cfg["server"]
	if !ok {
		return out
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

func systemUsername() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "user"
}
