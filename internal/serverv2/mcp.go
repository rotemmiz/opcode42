package serverv2

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/mcp"
	"github.com/rotemmiz/opcode42/internal/worktree"
)

// nativeMCP shares negotiated connections between catalog requests and turns
// in the same location. First-request cancellation does not cancel activation.
type nativeMCP struct {
	cwd    string
	events *eventFeed
	ctx    context.Context
	cancel context.CancelFunc
	config *configRoutes

	mu     sync.Mutex
	closed bool
	scopes map[string]*mcpLocation
	work   sync.WaitGroup
}

type mcpLocation struct {
	manager     *mcp.Manager
	done        chan struct{}
	transitions sync.Map // server name → *sync.Mutex
	settings    sync.Mutex
	policies    []permissionRule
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
	for range formValues(r.URL.RawQuery, "location") {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Query", "location", "Expected object"))
		return sessionLocation{}, "", false
	}
	location, directory, ok := nativeWorkspaceLocation(w, r, runtime.cwd)
	return location, worktree.Resolve(directory), ok
}

func (runtime *nativeMCP) scope(directory string) (*mcpLocation, error) {
	directory = worktree.Resolve(directory)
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
		documents, err = config.LoadV2Documents(directory)
		if err != nil {
			return nil, err
		}
	}
	permission, err := loadPermissionConfig(documents)
	if err != nil {
		return nil, err
	}
	servers := nativeMCPConfig(documents, directory, permission.policies)
	scope = &mcpLocation{
		manager:   mcp.NewNativeManager(servers).WithBus(mcpLocationEvents{runtime.events, directory, runtime.ctx}),
		done:      make(chan struct{}),
		policies:  permission.policies,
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
			scope.manager.Activate(runtime.ctx, name)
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
	for name, server := range servers {
		if permissionRuleEffect(policies, "mcp.use", name) == permissionDeny {
			delete(servers, name)
			continue
		}
		entry, _ := entries[name].(map[string]any)
		servers[name] = scopedMCPServer(server, entry, timeout, directory)
	}
	return servers
}

func scopedMCPServer(server mcp.Server, entry, defaults map[string]any, directory string) mcp.Server {
	server.NativeV2 = true
	server.Protocol, _ = entry["protocol"].(string)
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
	server.ExecutionTimeout = mcpConfigTimeout(timeout["execution"])
	return server
}

func mcpConfigTimeout(value any) int {
	ms, _ := value.(float64)
	const largest = (1<<63 - 1) / int64(time.Millisecond)
	return int(max(0, min(ms, float64(largest))))
}

type mcpLocationEvents struct {
	feed      *eventFeed
	directory string
	ctx       context.Context
}

func (events mcpLocationEvents) Publish(kind string, data any) {
	if events.ctx.Err() == nil {
		events.feed.publishVolatile(kind, events.directory, data)
	}
}

func (runtime *nativeMCP) manager(ctx context.Context, directory string) (*mcp.Manager, error) {
	scope, err := runtime.scope(directory)
	if err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-scope.done:
		return scope.manager, nil
	}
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
		workers.Go(func() {
			scope.manager.Close()
			<-scope.done
		})
	}
	done := make(chan struct{})
	go func() {
		workers.Wait()
		runtime.work.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
