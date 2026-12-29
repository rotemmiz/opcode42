package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

type v2PluginRegistrations struct {
	Methods         map[string]json.RawMessage `json:"methods"`
	Worktrees       []string                   `json:"worktrees"`
	VCSInit         bool                       `json:"vcsInit"`
	ReferenceEditor bool                       `json:"referenceEditor"`
}

type v2PluginActivation struct {
	ID                    string `json:"pluginID"`
	Unresolved            bool   `json:"unresolved"`
	Version               string `json:"version"`
	Server                string `json:"server"`
	GUIPath               string `json:"guiPath"`
	TUI                   bool   `json:"tui"`
	RPC                   bool   `json:"rpc"`
	AgentTransforms       bool   `json:"agentTransforms"`
	SkillTransforms       bool   `json:"skillTransforms"`
	IntegrationTransforms bool   `json:"integrationTransforms"`
	ArtifactTransforms    bool   `json:"artifactTransforms"`
	WebSearchTransforms   bool   `json:"webSearchTransforms"`

	Sources  []v2PluginSource `json:"sources"`
	ModuleID uint64           `json:"moduleID"`

	v2PluginRegistrations
}

func (plugin *V2Plugin) activation(ctx context.Context, method string, params any) (*v2PluginActivation, error) {
	raw, err := plugin.peer.call(ctx, method, params)
	if err != nil {
		return nil, err
	}
	var report v2PluginActivation
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, err
	}
	if report.ID == "" && !report.Unresolved {
		return nil, errors.New("V2 plugin host did not return a plugin ID")
	}
	return &report, nil
}

func (plugin *V2Plugin) setIdentity(report *v2PluginActivation) {
	plugin.id = report.ID
	plugin.unresolved = report.Unresolved
	plugin.localModule = report.ModuleID
	if len(report.Sources) > 0 {
		plugin.setLocalSources(report.Sources)
	}
	if report.Version != "" {
		plugin.source["version"] = report.Version
	}
	plugin.server = report.Server != ""
	plugin.guiPath, plugin.tui, plugin.rpc = report.GUIPath, report.TUI, report.RPC
}

func (plugin *V2Plugin) setRegistrations(report *v2PluginActivation) {
	plugin.registrations.Store(&report.v2PluginRegistrations)
	plugin.integrations.Store(report.IntegrationTransforms)
	plugin.artifacts.Store(report.ArtifactTransforms)
	plugin.webSearch.Store(report.WebSearchTransforms)
	plugin.agents.Store(report.AgentTransforms)
	plugin.skills.Store(report.SkillTransforms)
}

// A suspended peer keeps its previous policy visible until a replacement or
// recovery settles. Its handlers are unavailable while the old setup is undone.
type v2PluginPolicy struct {
	permissionHook uint64
	agents         bool
}

func (host *V2Host) replaceLocalPlugin(directory string, scope *v2PluginScope, previous, candidate *V2Plugin, useShared bool, previousEntry string) error {
	stopped := false
	err := host.start(candidate, directory, candidate.spec, scope, useShared, previousEntry, previous, func(ctx context.Context) error {
		if previous.guiOnly {
			return nil
		}
		previous.suspension.Store(&v2PluginPolicy{
			permissionHook: previous.PermissionHookVersion(),
			agents:         previous.EditsAgents(),
		})
		if _, err := previous.peer.call(ctx, "shutdown", nil); err != nil {
			previous.closePeer(ctx, true)
			return fmt.Errorf("retire previous plugin setup: %w", err)
		}
		stopped = true
		return nil
	})
	if err == nil || !stopped || candidate.id != previous.id {
		return err
	}

	// The worker retains the loaded definition and the old options, so this
	// recovery also works when the files on disk no longer contain that setup.
	ctx, cancel := context.WithTimeout(scope.ctx, readyTimeout)
	defer cancel()
	report, restoreErr := previous.activation(ctx, "activate", nil)
	if policy := previous.suspension.Load(); restoreErr == nil &&
		(policy.permissionHook != 0 && previous.permissionHook.Load()%2 == 0 || policy.agents && !report.AgentTransforms) {
		_, shutdownErr := previous.peer.call(ctx, "shutdown", nil)
		restoreErr = errors.Join(errors.New("previous V2 plugin did not restore its policy registrations"), shutdownErr)
	}
	if restoreErr != nil {
		previous.closePeer(ctx, ctx.Err() != nil)
		return errors.Join(err, fmt.Errorf("restore previous plugin setup: %w", restoreErr))
	}
	previous.setRegistrations(report)
	previous.suspension.Store(nil)
	return err
}
