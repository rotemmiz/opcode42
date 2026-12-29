package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/session"
)

type permissionHook struct {
	worker  *pluginbridge.V2Plugin
	version uint64
}

type permissionState struct {
	row        session.ReadRow
	policy     configuredPermission
	grants     []session.V2SavedPermission
	hooks      []permissionHook
	evaluation permissionEvaluation
}

func (permissions *permissionRuntime) hooks(directory string) []permissionHook {
	config := permissions.writer.config
	if config == nil || config.plugins == nil || config.plugins.host == nil {
		return nil
	}
	var hooks []permissionHook
	for _, worker := range config.plugins.host.Current(resolveLocationPath(permissions.writer.cwd, directory)) {
		if version := worker.PermissionHookVersion(); version != 0 {
			hooks = append(hooks, permissionHook{worker, version})
		}
	}
	return hooks
}

func (permissions *permissionRuntime) permissionState(ctx context.Context, sessionID string, input permissionInput) (permissionState, error) {
	row, err := permissions.session(ctx, sessionID)
	if err != nil {
		return permissionState{}, err
	}
	if input.location != "" && resolveLocationPath(permissions.writer.cwd, row.Directory) != input.location {
		return permissionState{}, session.ErrNotFound
	}
	policy, grants, err := permissions.configured(ctx, row, input.Agent)
	if err != nil {
		return permissionState{}, err
	}
	evaluation := policy.evaluateBase(input, grants)
	var hooks []permissionHook
	if evaluation.decision.Effect != permissionDeny {
		hooks = permissions.hooks(row.Directory)
	}
	return permissionState{row, policy, grants, hooks, evaluation}, nil
}

// lockEvaluation returns the current decision with the session mutation lock held.
// Workers are invoked between snapshots so an evaluate hook can update the session.
func (permissions *permissionRuntime) lockEvaluation(ctx context.Context, sessionID string, input permissionInput) (permissionState, func(), error) {
	for range 3 {
		unlock := permissions.writer.lockMutations()
		before, err := permissions.permissionState(ctx, sessionID, input)
		if err != nil {
			unlock()
			return permissionState{}, nil, err
		}
		if len(before.hooks) == 0 {
			return before, unlock, nil
		}
		unlock()
		decision, err := before.runHooks(ctx, input)
		if err != nil {
			return permissionState{}, nil, err
		}
		unlock = permissions.writer.lockMutations()
		after, err := permissions.permissionState(ctx, sessionID, input)
		if err != nil {
			unlock()
			return permissionState{}, nil, err
		}
		if !sameSessionOwner(after.row, before.row) {
			unlock()
			return permissionState{}, nil, session.ErrNotFound
		}
		if len(after.hooks) == 0 {
			return after, unlock, nil
		}
		if slices.Equal(before.hooks, after.hooks) && reflect.DeepEqual(before.policy, after.policy) &&
			slices.Equal(before.grants, after.grants) {
			after.evaluation.decision = decision
			return after, unlock, nil
		}
		unlock()
	}
	return permissionState{}, nil, errors.New("V2 permission policy changed during evaluation")
}

func (state permissionState) runHooks(ctx context.Context, input permissionInput) (permissionDecision, error) {
	type result struct {
		Effect  permissionEffect `json:"effect"`
		Message string           `json:"message,omitempty"`
	}
	event := struct {
		SessionID string            `json:"sessionID"`
		Agent     *string           `json:"agent,omitempty"`
		Action    string            `json:"action"`
		Resources []string          `json:"resources"`
		Metadata  map[string]any    `json:"metadata,omitempty"`
		Source    *permissionSource `json:"source,omitempty"`
		result
	}{state.row.ID, input.Agent, input.Action, input.Resources, input.Metadata, input.Source,
		result{state.evaluation.decision.Effect, state.evaluation.decision.Message}}
	if event.Resources == nil {
		event.Resources = []string{}
	}
	for _, hook := range state.hooks {
		reply, err := hook.worker.Call(ctx, "permission.hook.evaluate", event)
		if err != nil {
			return permissionDecision{}, err
		}
		var edited result
		if err := json.Unmarshal(reply, &edited); err != nil {
			return permissionDecision{}, err
		}
		switch edited.Effect {
		case permissionAllow, permissionAsk, permissionDeny:
			event.result = edited
		default:
			return permissionDecision{}, errors.New("invalid V2 permission hook effect")
		}
	}
	return permissionDecision{Effect: event.Effect, Message: event.Message}, nil
}
