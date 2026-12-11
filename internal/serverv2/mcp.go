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

	mu     sync.Mutex
	closed bool
	scopes map[string]*mcpLocation
}

type mcpLocation struct {
	manager *mcp.Manager
	ready   chan struct{}
	done    chan struct{}
	initial map[string]mcp.Status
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
	documents, err := config.LoadDocuments(directory)
	if err != nil {
		return nil, err
	}
	servers, initial, err := nativeMCPConfig(documents, directory)
	if err != nil {
		return nil, err
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.closed {
		return nil, context.Canceled
	}
	if scope, exists := runtime.scopes[directory]; exists {
		return scope, nil
	}
	if len(initial) == 0 {
		runtime.scopes[directory] = nil
		return nil, nil
	}
	scope = &mcpLocation{
		manager: mcp.NewManager(servers).WithBus(mcpLocationEvents{runtime.events, directory}),
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
		initial: initial,
	}
	runtime.scopes[directory] = scope
	go func() {
		defer close(scope.done)
		statuses := scope.manager.Status(runtime.ctx)
		close(scope.ready)
		if runtime.ctx.Err() != nil {
			return
		}
		names := slices.Sorted(maps.Keys(initial))
		for _, name := range names {
			runtime.events.publishVolatile("mcp.status.changed", directory, map[string]string{"server": name})
		}
		scope.manager.ResourceCatalog(runtime.ctx)
		if runtime.ctx.Err() != nil {
			return
		}
		for _, name := range names {
			if statuses[name].Status == "connected" {
				runtime.events.publishVolatile("mcp.resources.changed", directory, map[string]string{"server": name})
			}
		}
	}()
	return scope, nil
}

func nativeMCPConfig(documents []map[string]any, directory string) (map[string]mcp.Server, map[string]mcp.Status, error) {
	entries, timeout := make(map[string]any), make(map[string]any)
	for _, document := range documents {
		group, _ := document["mcp"].(map[string]any)
		servers, _ := group["servers"].(map[string]any)
		defaults, _ := group["timeout"].(map[string]any)
		maps.Copy(entries, servers)
		maps.Copy(timeout, defaults)
	}
	if len(entries) == 0 {
		return nil, nil, nil
	}
	permission, err := loadPermissionConfig(documents)
	if err != nil {
		return nil, nil, err
	}
	servers := mcp.ParseConfig(map[string]any{"mcp": entries})
	initial := make(map[string]mcp.Status, len(servers))
	for name, server := range servers {
		if permissionRuleEffect(permission.policies, "mcp.use", name) == permissionDeny {
			delete(servers, name)
			continue
		}
		server.NativeV2 = true
		entry, _ := entries[name].(map[string]any)
		if disabled, ok := entry["disabled"].(bool); ok {
			server.Enabled = new(!disabled)
		}
		if server.Type == "local" {
			cwd, _ := entry["cwd"].(string)
			server.Directory = worktree.Resolve(resolveLocationPath(directory, cwd))
		}
		serverTimeout := maps.Clone(timeout)
		overrides, _ := entry["timeout"].(map[string]any)
		maps.Copy(serverTimeout, overrides)
		server.Timeout = mcpConfigTimeout(serverTimeout["startup"])
		server.ExecutionTimeout = mcpConfigTimeout(serverTimeout["execution"])
		status := mcp.Status{Status: "pending"}
		if server.Enabled != nil && !*server.Enabled {
			status.Status = "disabled"
		} else if entry["protocol"] == "2026-07-28" {
			initial[name] = mcp.Status{Status: "failed", Error: "MCP protocol 2026-07-28 is unavailable"}
			delete(servers, name)
			continue
		}
		initial[name], servers[name] = status, server
	}
	return servers, initial, nil
}

func mcpConfigTimeout(value any) int {
	ms, _ := value.(float64)
	const largest = (1<<63 - 1) / int64(time.Millisecond)
	return int(max(0, min(ms, float64(largest))))
}

type mcpLocationEvents struct {
	feed      *eventFeed
	directory string
}

func (events mcpLocationEvents) Publish(kind string, data any) {
	events.feed.publishVolatile(kind, events.directory, data)
}

func (runtime *nativeMCP) manager(ctx context.Context, directory string) (*mcp.Manager, error) {
	scope, err := runtime.scope(directory)
	if err != nil || scope == nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-scope.ready:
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
	if scope != nil {
		statuses := scope.initial
		select {
		case <-scope.ready:
			statuses = maps.Clone(statuses)
			maps.Copy(statuses, scope.manager.Status(r.Context()))
		default:
		}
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
	if scope != nil {
		select {
		case <-scope.ready:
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
		default:
		}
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
		if scope == nil {
			continue
		}
		workers.Go(func() {
			scope.manager.Close()
			<-scope.done
		})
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
