package serverv2

import (
	"context"
	"errors"
	"net/http"
	"net/url"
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
	lock, _ := scope.transitions.LoadOrStore(name, &sync.Mutex{})
	mutation := lock.(*sync.Mutex)
	mutation.Lock()
	defer mutation.Unlock()
	if err := runtime.ctx.Err(); err != nil {
		return err
	}
	switch action {
	case "add":
		if permissionRuleEffect(scope.policies, "mcp.use", name) != permissionDeny {
			servers := mcp.ParseConfig(map[string]any{"mcp": map[string]any{name: entry}})
			scope.manager.Add(runtime.ctx, name, scopedMCPServer(servers[name], entry, nil, directory))
		}
		return nil
	case "remove":
		return scope.manager.Remove(runtime.ctx, name)
	case "connect":
		return scope.manager.Connect(runtime.ctx, name)
	case "disconnect":
		return scope.manager.Disconnect(runtime.ctx, name)
	}
	return nil
}
