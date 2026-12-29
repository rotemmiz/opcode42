package serverv2

import (
	"context"
	"errors"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type modelResolveEvent struct {
	SessionID string             `json:"sessionID"`
	Agent     string             `json:"agent"`
	Kind      string             `json:"kind"`
	Model     session.V2ModelRef `json:"model"`
}

func (runtime *promptRuntime) resolveSessionModel(ctx context.Context, row session.ReadRow, directory, kind string) (v2provider.Selection, error) {
	model := session.V2ModelRef{ProviderID: row.ProviderID, ID: row.ModelID}
	if row.ProviderID != "" && row.ModelID != "" {
		model.Variant = new(nativeSessionVariant(row))
	} else if row.Native != nil {
		model.Variant = row.Native.Variant
	}
	return runtime.resolveModelRequest(ctx, directory, row.Agent, modelResolveEvent{SessionID: row.ID, Kind: kind, Model: model})
}

func (runtime *promptRuntime) resolveModelRequest(ctx context.Context, directory, agent string, event modelResolveEvent) (v2provider.Selection, error) {
	if runtime.resolver == nil {
		return v2provider.Selection{}, errors.New("no model provider is configured")
	}
	variant := ""
	if event.Model.Variant != nil {
		variant = *event.Model.Variant
	}
	resolver, supportsHook := runtime.resolver.(interface {
		ResolveWithModelHook(context.Context, string, string, string, string, string, v2provider.ModelResolveHook) (v2provider.Selection, error)
	})
	if supportsHook {
		hooks, err := runtime.plugins.sessionHooks(ctx, directory)
		if err != nil {
			return v2provider.Selection{}, err
		}
		const method = "session.hook.experimental.model.resolve"
		if hooks.has(method) {
			return resolver.ResolveWithModelHook(ctx, directory, agent, event.Model.ProviderID, event.Model.ID, variant,
				func(selectedAgent string, model session.V2ModelRef) (session.V2ModelRef, error) {
					if event.Agent == "" {
						event.Agent = selectedAgent
					}
					event.Model = model
					result, err := triggerSessionHook(ctx, hooks, method, event)
					return result.Model, err
				})
		}
	}
	return runtime.resolver.Resolve(ctx, directory, agent, event.Model.ProviderID, event.Model.ID, variant)
}
