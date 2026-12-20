package serverv2

import (
	"context"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/mcp"
	"github.com/rotemmiz/opcode42/internal/storage"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

// nativeMCP shares negotiated connections between catalog requests and turns
// in the same location. First-request cancellation does not cancel activation.
type nativeMCP struct {
	cwd       string
	events    *eventFeed
	ctx       context.Context
	cancel    context.CancelFunc
	config    *configRoutes
	locations *locationLifecycle
	skillDB   *storage.DB

	mu     sync.Mutex
	closed bool
	scopes map[string]*mcpLocation
}

type mcpLocation struct {
	ctx         context.Context
	cancel      context.CancelCauseFunc
	manager     *mcp.Manager
	done        chan struct{}
	work        sync.WaitGroup
	transitions sync.Map // server name → *sync.Mutex
	settings    sync.Mutex
	policies    []permissionRule
	skills      bool
	overrides   map[string]*mcp.Server // nil suppresses the file-backed entry
}

func newNativeMCP(parent context.Context, cwd string, events *eventFeed) *nativeMCP {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &nativeMCP{cwd: cwd, events: events, ctx: ctx, cancel: cancel, scopes: make(map[string]*mcpLocation)}
}

func (runtime *nativeMCP) location(w http.ResponseWriter, r *http.Request) (sessionLocation, string, bool) {
	if !validLocationQuery(w, r) {
		return sessionLocation{}, "", false
	}
	return nativeWorkspaceLocation(w, r, runtime.cwd)
}

func (runtime *nativeMCP) scope(directory string) (*mcpLocation, error) {
	runtime.mu.Lock()
	scope, exists := runtime.scopes[directory]
	closed := runtime.closed
	runtime.mu.Unlock()
	if closed {
		return nil, context.Canceled
	}
	if exists {
		return scope, nil
	}
	var location *configLocation
	var err error
	if runtime.config != nil {
		location, err = runtime.config.location(directory)
		if err != nil {
			return nil, err
		}
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.closed {
		return nil, context.Canceled
	}
	if scope, exists := runtime.scopes[directory]; exists {
		return scope, nil
	}
	var documents []map[string]any
	if location != nil {
		documents = config.EntryDocuments(*location.entries.Load())
	} else {
		documents, err = runtime.config.v2Loader().Documents(directory)
		if err != nil {
			return nil, err
		}
	}
	permission, err := loadPermissionConfig(documents)
	if err != nil {
		return nil, err
	}
	servers := nativeMCPConfig(documents, directory, permission.policies)
	ctx, cancel := context.WithCancelCause(runtime.ctx)
	scope = &mcpLocation{
		ctx:       ctx,
		cancel:    cancel,
		manager:   mcp.NewNativeManager(servers).WithBus(mcpLocationEvents{runtime, directory, ctx}).WithSkillCache(runtime.skillDB, directory),
		done:      make(chan struct{}),
		policies:  permission.policies,
		skills:    mcpSkillFlag(documents),
		overrides: make(map[string]*mcp.Server),
	}
	runtime.scopes[directory] = scope
	if len(servers) == 0 {
		close(scope.done)
		return scope, nil
	}
	var starts sync.WaitGroup
	for name := range servers {
		lock := new(sync.Mutex)
		lock.Lock()
		scope.transitions.Store(name, lock)
		starts.Go(func() {
			defer lock.Unlock()
			scope.manager.Activate(ctx, name)
		})
	}
	go func() {
		starts.Wait()
		close(scope.done)
	}()
	return scope, nil
}

func nativeMCPConfig(documents []map[string]any, directory string, policies []permissionRule) map[string]mcp.Server {
	entries, timeout := make(map[string]any), make(map[string]any)
	for _, document := range documents {
		group, _ := document["mcp"].(map[string]any)
		servers, _ := group["servers"].(map[string]any)
		defaults, _ := group["timeout"].(map[string]any)
		maps.Copy(entries, servers)
		maps.Copy(timeout, defaults)
	}
	servers := mcp.ParseConfig(map[string]any{"mcp": entries})
	skills := mcpSkillFlag(documents)
	for name, server := range servers {
		if permissionRuleEffect(policies, "mcp.use", name) == permissionDeny {
			delete(servers, name)
			continue
		}
		entry, _ := entries[name].(map[string]any)
		server = scopedMCPServer(server, entry, timeout, directory)
		server.Skills = skills
		servers[name] = server
	}
	return servers
}

func mcpSkillFlag(documents []map[string]any) bool {
	var explicit, all *bool
	for token := range strings.SplitSeq(os.Getenv("OPENCODE_FLAGS"), ",") {
		key, disabled := strings.CutPrefix(strings.TrimSpace(token), "-")
		switch key {
		case "mcp_skills":
			explicit = new(!disabled)
		case "all":
			all = new(!disabled)
		}
	}
	if explicit != nil {
		return *explicit
	}
	if all != nil && *all {
		return true
	}
	var experimental map[string]any
	var global *bool
	for _, document := range slices.Backward(documents) {
		entry, _ := document["experimental"].(map[string]any)
		if experimental == nil {
			experimental = entry
		}
		if enabled, ok := entry["all_flags"].(bool); ok && global == nil {
			global = &enabled
		}
	}
	if enabled, ok := experimental["mcp_skills"].(bool); ok {
		return enabled
	}
	return global != nil && *global
}

func scopedMCPServer(server mcp.Server, entry, defaults map[string]any, directory string) mcp.Server {
	server.NativeV2 = true
	server.Protocol, _ = entry["protocol"].(string)
	if enabled, ok := entry["codemode"].(bool); ok {
		server.CodeModeDisabled = !enabled
	}
	if disabled, ok := entry["disabled"].(bool); ok {
		server.Enabled = new(!disabled)
	}
	if server.Type == "local" {
		cwd, _ := entry["cwd"].(string)
		server.Directory = worktree.Resolve(resolveLocationPath(directory, cwd))
	}
	timeout := maps.Clone(defaults)
	if timeout == nil {
		timeout, _ = entry["timeout"].(map[string]any)
	} else {
		overrides, _ := entry["timeout"].(map[string]any)
		maps.Copy(timeout, overrides)
	}
	server.Timeout = mcpConfigTimeout(timeout["startup"])
	server.CatalogTimeout = mcpConfigTimeout(timeout["catalog"])
	server.ExecutionTimeout = mcpConfigTimeout(timeout["execution"])
	return server
}

func mcpConfigTimeout(value any) int {
	ms, _ := value.(float64)
	const largest = (1<<63 - 1) / int64(time.Millisecond)
	return int(max(0, min(ms, float64(largest))))
}

type mcpLocationEvents struct {
	runtime   *nativeMCP
	directory string
	ctx       context.Context
}

func (events mcpLocationEvents) Publish(kind string, data any) {
	events.runtime.mu.Lock()
	defer events.runtime.mu.Unlock()
	if events.ctx.Err() == nil {
		if kind != "mcp.skills.changed" {
			events.runtime.events.publishVolatile(kind, events.directory, data)
		}
		if (kind == "mcp.skills.changed" || kind == "mcp.status.changed") && events.runtime.config != nil {
			events.runtime.config.changed()
		}
	}
}

func (runtime *nativeMCP) manager(ctx context.Context, directory string) (*mcp.Manager, error) {
	scope, err := runtime.scope(directory)
	if err != nil {
		return nil, err
	}
	if err := scope.wait(ctx); err != nil {
		return nil, err
	}
	return scope.manager, nil
}

func (runtime *nativeMCP) reconnectSkill(ctx context.Context, directory string, skill mcp.Skill, readErr error) mcp.Skill {
	runtime.mu.Lock()
	scope := runtime.scopes[directory]
	runtime.mu.Unlock()
	if scope == nil {
		return skill
	}
	transition := scope.transitionLock(skill.ServerName())
	transition.Lock()
	defer transition.Unlock()
	if ctx.Err() != nil {
		return skill
	}
	return scope.manager.ReconnectSkill(scope.ctx, skill, readErr)
}

func (runtime *nativeMCP) confirmSkill(ctx context.Context, directory, server, uri string, allowed func(string) bool) (mcp.Skill, error) {
	scope, err := runtime.scope(directory)
	if err != nil {
		return mcp.Skill{}, err
	}
	// Startup holds this server's transition lock until its connection is ready.
	if lock, ok := scope.transitions.Load(server); ok {
		transition := lock.(*sync.Mutex)
		transition.Lock()
		defer transition.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return mcp.Skill{}, err
	}
	if err := scope.ctx.Err(); err != nil {
		return mcp.Skill{}, err
	}
	return scope.manager.ConfirmSkill(ctx, scope.ctx, server, uri, allowed)
}

// A model step keeps the manager it advertised. Its next step can use a
// replacement after a reload without dispatching old calls to a new process.
func (runtime *nativeMCP) forStep(ctx context.Context, directory string) (*mcpLocation, error) {
	directory = resolveLocationPath(runtime.cwd, directory)
	var release func()
	if runtime.locations != nil {
		release = runtime.locations.acquire(directory)
	}
	scope, err := runtime.scope(directory)
	if release != nil {
		release()
	}
	if err != nil {
		return nil, err
	}
	if scope.wait(ctx) != nil {
		return nil, ctx.Err()
	}
	return scope, nil
}

func (scope *mcpLocation) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-scope.ctx.Done():
		return scope.ctx.Err()
	case <-scope.done:
		return scope.ctx.Err()
	}
}

func (runtime *nativeMCP) detach(directory string) *mcpLocation {
	runtime.mu.Lock()
	scope := runtime.scopes[directory]
	if scope != nil {
		delete(runtime.scopes, directory)
		scope.cancel(locationInteractionCancelled)
	}
	runtime.mu.Unlock()
	return scope
}

// trackWork admits work before location eviction or daemon shutdown starts waiting.
func (runtime *nativeMCP) trackWork(directory string, scope *mcpLocation) bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.closed || runtime.scopes[directory] != scope {
		return false
	}
	scope.work.Add(1)
	return true
}

func (scope *mcpLocation) close() {
	scope.manager.Close()
	<-scope.done
	scope.work.Wait()
}

func (runtime *nativeMCP) list(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := runtime.location(w, r)
	if !ok {
		return
	}
	scope, err := runtime.scope(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	type row struct {
		Name   string     `json:"name"`
		Status mcp.Status `json:"status"`
		Title  string     `json:"title,omitempty"`
	}
	rows := []row{}
	statuses := scope.manager.Status(r.Context())
	for _, name := range slices.Sorted(maps.Keys(statuses)) {
		status := statuses[name]
		if status.Status == "needs_client_registration" {
			status.Status = "needs_auth"
		}
		if status.Status == "needs_auth" && status.Error == "" {
			status.Error = "MCP authentication required"
		}
		rows = append(rows, row{name, status, status.Title})
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, rows})
}

type nativeMCPResource struct {
	Server      string `json:"server"`
	Name        string `json:"name"`
	URI         string `json:"uri,omitempty"`
	URITemplate string `json:"uriTemplate,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

func (runtime *nativeMCP) resources(w http.ResponseWriter, r *http.Request) {
	location, directory, ok := runtime.location(w, r)
	if !ok {
		return
	}
	scope, err := runtime.scope(directory)
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	resources, templates := []nativeMCPResource{}, []nativeMCPResource{}
	listed, patterns := scope.manager.ResourceCatalog(r.Context())
	for _, item := range listed {
		resource := item.Resource
		resources = append(resources, nativeMCPResource{
			Server: item.Server, Name: resource.Name, URI: resource.URI, Description: resource.Description, MIMEType: resource.MIMEType,
		})
	}
	for _, item := range patterns {
		template := item.Template
		if template.URITemplate == nil || template.URITemplate.Template == nil {
			continue
		}
		templates = append(templates, nativeMCPResource{
			Server: item.Server, Name: template.Name, URITemplate: template.URITemplate.Raw(),
			Description: template.Description, MIMEType: template.MIMEType,
		})
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, map[string][]nativeMCPResource{"resources": resources, "templates": templates}})
}

func (runtime *nativeMCP) close(ctx context.Context) error {
	runtime.mu.Lock()
	runtime.closed = true
	scopes := slices.Collect(maps.Values(runtime.scopes))
	runtime.mu.Unlock()
	runtime.cancel()
	var workers sync.WaitGroup
	for _, scope := range scopes {
		workers.Go(scope.close)
	}
	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
