package serverv2

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/session"
)

type agentSnapshot struct {
	documents    []map[string]any
	base         []map[string]any
	workers      []*pluginbridge.V2Plugin
	rows         []map[string]any
	agents       map[string]permissionAgent
	defaultAgent string
}

var errAgentProjectionUnavailable = errors.New("V2 agent transforms are unavailable")

func (routes *configRoutes) agentPermission(directory string, row session.ReadRow, agent *string) (configuredPermission, error) {
	return readConfiguredPermission(routes.v2Loader(), directory, row, agent, func(documents []map[string]any) (*agentSnapshot, bool) {
		return routes.agentTransforms(directory, documents)
	})
}

func (routes *configRoutes) agentWorkers(directory string) []*pluginbridge.V2Plugin {
	if routes == nil || routes.plugins == nil || routes.plugins.host == nil {
		return nil
	}
	workers := routes.plugins.host.Current(directory)
	return slices.DeleteFunc(slices.Clone(workers), func(worker *pluginbridge.V2Plugin) bool { return !worker.EditsAgents() })
}

func (routes *configRoutes) agentTransforms(directory string, documents []map[string]any) (*agentSnapshot, bool) {
	workers := routes.agentWorkers(directory)
	if len(workers) == 0 {
		return nil, false
	}
	routes.mu.Lock()
	scope := routes.scopes[directory]
	routes.mu.Unlock()
	if scope != nil {
		snapshot := scope.agents.Load()
		if snapshot != nil && slices.Equal(snapshot.workers, workers) && reflect.DeepEqual(snapshot.documents, documents) {
			return snapshot, true
		}
	}
	return nil, true
}

func (routes *configRoutes) refreshAgentSnapshot(directory string, force bool) error {
	routes.mu.Lock()
	scope := routes.scopes[directory]
	routes.mu.Unlock()
	if scope == nil {
		return nil
	}
	scope.reload.Lock()
	defer scope.reload.Unlock()
	documents, err := routes.v2Loader().Documents(directory)
	if err != nil {
		return err
	}
	return routes.publishAgentSnapshot(directory, scope, documents, force)
}

// Build the policy projection outside the session mutation lock. An active
// transform with unavailable or stale data must not imply an allow.
func (routes *configRoutes) publishAgentSnapshot(directory string, scope *configLocation, documents []map[string]any, force bool) error {
	workers := routes.agentWorkers(directory)
	if len(workers) == 0 {
		if scope.agents.Swap(nil) != nil {
			routes.runtime.events.publishVolatile("agent.updated", directory, struct{}{})
		}
		return nil
	}
	permission, err := loadPermissionConfig(documents)
	if err != nil {
		scope.agents.Store(nil)
		return err
	}
	base := baseAgentCatalog(directory, documents, permission)
	previous := scope.agents.Load()
	if !force && previous != nil && slices.Equal(previous.workers, workers) &&
		reflect.DeepEqual(previous.documents, documents) && reflect.DeepEqual(previous.base, base) {
		return nil
	}
	input := agentEditorPayload{Rows: base, Default: permission.defaultAgent}
	for _, worker := range workers {
		reply, err := worker.Call(scope.ctx, "agent.apply", input)
		if err != nil {
			scope.agents.Store(nil)
			return err
		}
		var edited agentEditorPayload
		if err := json.Unmarshal(reply, &edited); err != nil {
			scope.agents.Store(nil)
			return err
		}
		input = edited
	}
	agents := make(map[string]permissionAgent, len(input.Rows))
	for _, row := range input.Rows {
		id, ok := row["id"].(string)
		if !ok || id == "" {
			scope.agents.Store(nil)
			return errors.New("invalid V2 agent transform result")
		}
		rules, err := documentPermissionRules(row, "permissions")
		if err != nil {
			scope.agents.Store(nil)
			return err
		}
		mode, _ := row["mode"].(string)
		hidden, _ := row["hidden"].(bool)
		_, configured := permission.agents[id]
		if configured {
			rules = appendBrowserVisibility(rules)
			row["permissions"] = rules
		}
		agents[id] = permissionAgent{mode: mode, hidden: hidden, rules: rules}
	}
	scope.agents.Store(&agentSnapshot{documents, base, workers, input.Rows, agents, input.Default})
	if previous == nil || previous.defaultAgent != input.Default || !reflect.DeepEqual(previous.rows, input.Rows) {
		routes.runtime.events.publishVolatile("agent.updated", directory, struct{}{})
	}
	return nil
}

type agentEditorPayload struct {
	Rows    []map[string]any `json:"rows"`
	Default string           `json:"default"`
}
