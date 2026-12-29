package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/rotemmiz/opcode42/internal/resource"
)

const skillsExtension = "io.modelcontextprotocol/skills"

type skillClient interface {
	conn
	GetServerCapabilities() mcp.ServerCapabilities
	GetTransport() transport.Interface
}

type skillConnection struct {
	server    string
	key       string
	client    skillClient
	ctx       context.Context
	cancel    context.CancelFunc
	timeout   time.Duration
	execution time.Duration

	// The Manager lock owns list replacement and coalesces notifications.
	entries   []Skill
	confirmed []Skill
	listed    bool
	revision  uint64
	loading   bool
	queued    bool

	cache *skillFileCache
	retry atomic.Pointer[skillRetry]
}

type skillFileCache struct {
	mu       sync.Mutex
	verified map[skillCacheKey][]byte
}

// Skill is a registered MCP skill whose files can be read from its owning connection.
type Skill struct {
	ID          string
	Description string

	name    string
	uri     string
	version string
	files   map[string]skillResource
	owner   *skillConnection
}

// Version binds approval to the advertised skill and every resource digest.
func (skill Skill) Version() string { return skill.version }

type skillResource struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type listedSkill struct {
	URI         string `json:"uri"`
	Frontmatter struct {
		Name        string  `json:"name"`
		Description *string `json:"description"`
	} `json:"frontmatter"`
	Resources listedSkillResources `json:"resources"`
}

type listedSkillResources []skillResource

func (resources *listedSkillResources) UnmarshalJSON(data []byte) error {
	if string(data) == `"dynamic"` {
		*resources = nil
		return nil
	}
	return json.Unmarshal(data, (*[]skillResource)(resources))
}

func newSkillConnection(ctx context.Context, server Server, key string, client skillClient) *skillConnection {
	timeout, execution := defaultTimeout, defaultNativeExecutionTimeout
	if server.Timeout > 0 {
		timeout = time.Duration(server.Timeout) * time.Millisecond
	}
	if server.ExecutionTimeout > 0 {
		execution = time.Duration(server.ExecutionTimeout) * time.Millisecond
	}
	ctx, cancel := context.WithCancel(ctx)
	return &skillConnection{
		server: server.Name, key: key, client: client, ctx: ctx, cancel: cancel, timeout: server.catalogTimeout(timeout), execution: execution,
		cache: &skillFileCache{verified: make(map[skillCacheKey][]byte)},
	}
}

func (m *Manager) attachSkillConnection(ctx context.Context, server Server, key string, connection conn) {
	client, ok := connection.(skillClient)
	if key == "" || !ok {
		return
	}
	caps := client.GetServerCapabilities()
	if _, ok := caps.Extensions[skillsExtension]; !ok || caps.Resources == nil {
		return
	}
	current := newSkillConnection(ctx, server, key, client)
	if previous := m.skills[server.Name]; previous != nil && previous.key == key {
		current.cache = previous.cache
		current.listed = previous.listed
		current.entries = skillsOnConnection(previous.entries, current)
		current.confirmed = skillsOnConnection(previous.confirmed, current)
		previous.cancel()
	}
	m.skills[server.Name] = current
}

func skillsOnConnection(skills []Skill, connection *skillConnection) []Skill {
	result := slices.Clone(skills)
	for i := range result {
		result[i].owner = connection
	}
	return result
}

// prepareSkillListing makes a previously verified listing visible during startup.
func (m *Manager) prepareSkillListing(ctx context.Context, server Server) string {
	var key string
	if server.Skills && server.enabled() {
		key = m.skillCacheKey(server)
	}
	m.mu.Lock()
	if current := m.skills[server.Name]; current != nil && current.key == key {
		m.mu.Unlock()
		return key
	}
	m.forgetSkillListing(server.Name)
	m.mu.Unlock()
	if key == "" || ctx.Err() != nil {
		return key
	}
	current := newSkillConnection(ctx, server, key, nil)
	current.entries, _ = current.decodeListing(server.Name, m.readSkillListing(ctx, key))
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || ctx.Err() != nil {
		current.cancel()
		return key
	}
	if m.skills == nil {
		m.skills = make(map[string]*skillConnection)
	}
	m.skills[server.Name] = current
	return key
}

func (m *Manager) forgetSkillListing(name string) {
	if skills := m.skills[name]; skills != nil {
		skills.cancel()
		delete(m.skills, name)
	}
}

// SkillCatalog returns the current lists without opening a connection or reading a file.
func (m *Manager) SkillCatalog() []Skill {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Skill
	names := slices.Sorted(maps.Keys(m.skills))
	for _, name := range names {
		result = append(result, m.skills[name].entries...)
	}
	for _, name := range names {
		result = append(result, m.skills[name].confirmed...)
	}
	return result
}

func (m *Manager) scheduleSkillList(name string, connection conn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.skills[name]
	if current == nil || current.client != connection || m.clients[name] != connection {
		return
	}
	if current.loading {
		current.queued = true
		return
	}
	current.loading = true
	go m.loadSkillList(name, current)
}

func (m *Manager) loadSkillList(name string, current *skillConnection) {
	for {
		ctx, cancel := context.WithTimeout(current.ctx, current.timeout)
		raw, err := current.list(ctx)
		cancel()
		if err != nil && current.ctx.Err() == nil {
			slog.Warn("list MCP skills", "server", name, "error", err)
		}
		entries, accepted := current.decodeListing(name, raw)
		m.mu.Lock()
		if m.skills[name] != current || current.ctx.Err() != nil {
			m.mu.Unlock()
			return
		}
		changed := err == nil && !reflect.DeepEqual(current.entries, entries)
		invalidate := err == nil && current.listed && (changed || len(entries) == 0)
		confirmationsChanged := invalidate && len(current.confirmed) != 0
		if err == nil {
			m.saveSkillListing(current.ctx, current.key, accepted)
			current.listed = true
		}
		if changed {
			current.entries = entries
		}
		if invalidate {
			current.confirmed = nil
			current.revision++
		}
		again := current.queued
		current.loading, current.queued = again, false
		m.mu.Unlock()
		if (changed || confirmationsChanged) && m.bus != nil {
			m.bus.Publish("mcp.skills.changed", map[string]string{"server": name})
		}
		if !again {
			return
		}
	}
}

var skillRequestID atomic.Uint64

func (c *skillConnection) list(ctx context.Context) ([]json.RawMessage, error) {
	var entries []json.RawMessage
	params := map[string]string{}
	cursors := map[string]bool{}
	for {
		var page struct {
			Skills []json.RawMessage `json:"skills"`
			Next   string            `json:"nextCursor"`
		}
		if err := c.request(ctx, "skills/list", params, &page); err != nil {
			return nil, err
		}
		if page.Skills == nil {
			return nil, errors.New("MCP skills list response requires a skills array")
		}
		entries = append(entries, page.Skills...)
		if page.Next == "" {
			return entries, nil
		}
		if cursors[page.Next] {
			return nil, errors.New("MCP skills list returned a repeated cursor")
		}
		cursors[page.Next] = true
		params["cursor"] = page.Next
	}
}

func (c *skillConnection) request(ctx context.Context, method string, params map[string]string, result any) error {
	request := transport.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(fmt.Sprintf("skill-%d", skillRequestID.Add(1))),
		Method: method, Params: params,
	}
	reply, err := c.client.GetTransport().SendRequest(ctx, request)
	if err != nil {
		return skillTransportError(err)
	}
	if reply.Error != nil {
		return reply.Error.AsError()
	}
	return json.Unmarshal(reply.Result, result)
}

func (c *skillConnection) decodeListing(name string, raw []json.RawMessage) ([]Skill, []listedSkill) {
	var entries []Skill
	accepted := make([]listedSkill, 0, len(raw))
	for _, row := range raw {
		var entry listedSkill
		if err := json.Unmarshal(row, &entry); err != nil {
			continue
		}
		if skill, ok := c.parse(entry); ok {
			entries = append(entries, skill)
			accepted = append(accepted, entry)
		}
	}
	return nameSkills(name, entries), accepted
}

func (c *skillConnection) parse(entry listedSkill) (Skill, bool) {
	if entry.Frontmatter.Name == "" || entry.Frontmatter.Description == nil || !strings.HasSuffix(entry.URI, "/SKILL.md") {
		return Skill{}, false
	}
	root := strings.TrimSuffix(entry.URI, "SKILL.md")
	files := map[string]skillResource{}
	for _, file := range entry.Resources {
		ref, atRoot := strings.CutPrefix(file.URI, root)
		if atRoot && resource.ValidV2SkillFile(ref) && file.Size >= 0 && strings.HasPrefix(file.Digest, "sha256:") {
			files[ref] = file
		}
	}
	if _, ok := files["SKILL.md"]; !ok {
		return Skill{}, false
	}
	return Skill{Description: *entry.Frontmatter.Description, name: entry.Frontmatter.Name,
		uri: entry.URI, version: skillVersion(c.server, entry), files: files, owner: c}, true
}

func skillVersion(server string, entry listedSkill) string {
	parts := []string{server, entry.URI}
	for _, file := range entry.Resources {
		parts = append(parts, file.URI+" "+file.Digest)
	}
	// Upstream sorts and length-prefixes the fields in UTF-16 code units.
	slices.SortFunc(parts[2:], func(a, b string) int {
		return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
	})
	hash := sha256.New()
	for _, part := range parts {
		_, _ = fmt.Fprintf(hash, "%d:%s", len(utf16.Encode([]rune(part))), part)
	}
	return fmt.Sprintf("sha256:%x", hash.Sum(nil))
}

func nameSkills(server string, entries []Skill) []Skill {
	prefix := skillIDPrefix(server)
	groups := map[string][]Skill{}
	var order []string
	for _, entry := range entries {
		if _, ok := groups[entry.name]; !ok {
			order = append(order, entry.name)
		}
		groups[entry.name] = append(groups[entry.name], entry)
	}
	var result []Skill
	for _, name := range order {
		group := groups[name]
		ids := []string{name}
		if len(group) > 1 {
			ids = distinctSkillPaths(group)
		}
		for i, entry := range group {
			entry.ID = prefix + ids[i]
			if !strings.ContainsAny(entry.ID, "/\\\x00") {
				result = append(result, entry)
			}
		}
	}
	return result
}

var skillServerEscape = strings.NewReplacer("/", "%2F", "\\", "%5C")

func skillIDPrefix(server string) string { return skillServerEscape.Replace(server) + ":" }

func distinctSkillPaths(group []Skill) []string {
	paths := make([][]string, len(group))
	ids := make([]string, len(group))
	longest := 0
	for i, entry := range group {
		paths[i] = skillPath(entry.uri)
		longest = max(longest, len(paths[i]))
	}
	for depth := 2; depth <= longest; depth++ {
		seen := map[string]bool{}
		for i, path := range paths {
			ids[i] = strings.Join(path[max(0, len(path)-depth):], ".")
			seen[ids[i]] = true
		}
		if len(seen) == len(group) {
			return ids
		}
	}
	for i, entry := range group {
		digest := sha256.Sum256([]byte(entry.uri))
		ids[i] = fmt.Sprintf("%s.%x", strings.Join(paths[i], "."), digest[:4])
	}
	return ids
}
