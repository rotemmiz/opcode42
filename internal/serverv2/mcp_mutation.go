package serverv2

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/mcp"
)

func (runtime *nativeMCP) change(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// routeEscapedPath supplies the encoded segment even without URL.RawPath.
		name, _ := url.PathUnescape(chi.URLParam(r, "server"))
		_, directory, ok := runtime.location(w, r)
		if !ok {
			return
		}
		var entry map[string]any
		if action == "add" {
			body, ok := readV2Payload(w, r, "mcpAdd")
			if !ok {
				return
			}
			entry = body["config"].(map[string]any)
		}
		err := runtime.transition(directory, name, action, entry)
		if errors.Is(err, mcp.ErrServerNotFound) {
			writeJSON(w, http.StatusNotFound, struct {
				apiError
				Server string `json:"server"`
			}{apiError{"McpServerNotFoundError", "MCP server not found: " + name}, name})
			return
		}
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// Transitions survive cancellation by the HTTP caller and finish in order for
// a given server. Daemon shutdown cancels and waits for admitted transitions.
func (runtime *nativeMCP) transition(directory, name, action string, entry map[string]any) error {
	scope, err := runtime.scope(directory)
	if err != nil {
		return err
	}
	runtime.mu.Lock()
	if runtime.closed {
		runtime.mu.Unlock()
		return context.Canceled
	}
	runtime.work.Add(1)
	runtime.mu.Unlock()
	defer runtime.work.Done()

	if action != "add" && !scope.manager.Exists(runtime.ctx, name) {
		return mcp.ErrServerNotFound
	}
	mutation := scope.transitionLock(name)
	mutation.Lock()
	defer mutation.Unlock()
	if err := runtime.ctx.Err(); err != nil {
		return err
	}
	switch action {
	case "add":
		servers := mcp.ParseConfig(map[string]any{"mcp": map[string]any{name: entry}})
		server := scopedMCPServer(servers[name], entry, nil, directory)
		scope.settings.Lock()
		scope.overrides[name] = &server
		denied := permissionRuleEffect(scope.policies, "mcp.use", name) == permissionDeny
		scope.settings.Unlock()
		if !denied {
			scope.manager.Add(runtime.ctx, name, server)
		}
		return nil
	case "remove":
		if err := scope.manager.Remove(runtime.ctx, name); err != nil {
			return err
		}
		scope.settings.Lock()
		scope.overrides[name] = nil
		scope.settings.Unlock()
	case "connect":
		return scope.manager.Connect(runtime.ctx, name)
	case "disconnect":
		return scope.manager.Disconnect(runtime.ctx, name)
	}
	return nil
}

func (scope *mcpLocation) transitionLock(name string) *sync.Mutex {
	lock, _ := scope.transitions.LoadOrStore(name, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

func (runtime *nativeMCP) refresh(directory string, documents []map[string]any) error {
	runtime.mu.Lock()
	scope := runtime.scopes[directory]
	if runtime.closed || scope == nil {
		runtime.mu.Unlock()
		return nil
	}
	runtime.work.Add(1)
	runtime.mu.Unlock()
	defer runtime.work.Done()

	permission, err := loadPermissionConfig(documents)
	if err != nil {
		return err
	}
	configured := nativeMCPConfig(documents, directory, permission.policies)
	names := make(map[string]struct{})
	for name := range configured {
		names[name] = struct{}{}
	}
	scope.settings.Lock()
	scope.policies = permission.policies
	for name := range scope.overrides {
		names[name] = struct{}{}
	}
	scope.settings.Unlock()
	for name := range scope.manager.Status(runtime.ctx) {
		names[name] = struct{}{}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if err := runtime.ctx.Err(); err != nil {
			return err
		}
		mutation := scope.transitionLock(name)
		mutation.Lock()
		scope.settings.Lock()
		server, present := configured[name]
		if override, ok := scope.overrides[name]; ok {
			present = override != nil && permissionRuleEffect(scope.policies, "mcp.use", name) != permissionDeny
			if present {
				server = *override
			}
		}
		scope.settings.Unlock()
		if present {
			scope.manager.Add(runtime.ctx, name, server)
		} else {
			_ = scope.manager.Remove(runtime.ctx, name)
		}
		mutation.Unlock()
	}
	return nil
}
