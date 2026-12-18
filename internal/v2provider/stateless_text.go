package v2provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/session"
)

// ErrNoTextModel indicates that base configuration offers no default chat model.
var ErrNoTextModel = errors.New("no available default text model")

// GenerationModelError identifies a missing model or a model for another capability.
type GenerationModelError struct {
	Ref        session.V2ModelRef
	Type       string
	Capability string
	Package    string
}

func (err GenerationModelError) Error() string {
	if err.Package != "" {
		return fmt.Sprintf("%s/%s has no %s API opencode can call (package %s)", err.Ref.ProviderID, err.Ref.ID, err.Capability, err.Package)
	}
	if err.Type != "" {
		return fmt.Sprintf("%s/%s is a %s model, not a %s model", err.Ref.ProviderID, err.Ref.ID, err.Type, err.Capability)
	}
	return fmt.Sprintf("Model not found: %s/%s", err.Ref.ProviderID, err.Ref.ID)
}

// ResolveStatelessText uses the base configuration and skips session agent settings.
func (r *Resolver) ResolveStatelessText(ctx context.Context, requested, recent *session.V2ModelRef) (Selection, error) {
	directory := config.GlobalConfigDir()
	cfg, err := r.config.Load("")
	if err != nil {
		return Selection{}, err
	}
	var ref modelRef
	if requested != nil {
		ref = modelRef{provider: requested.ProviderID, model: requested.ID}
		if requested.Variant != nil {
			ref.variant = *requested.Variant
		}
		if ref.provider == "" || ref.model == "" {
			return Selection{}, GenerationModelError{Ref: *requested, Capability: "chat"}
		}
	} else {
		ref, err = r.defaultTextModel(ctx, cfg, recent)
		if err != nil {
			return Selection{}, err
		}
	}
	return r.resolve(ctx, directory, cfg, "", ref, nil, true)
}

func (r *Resolver) defaultTextModel(ctx context.Context, cfg map[string]any, recent *session.V2ModelRef) (modelRef, error) {
	inventory, err := r.Inventory(ctx, cfg)
	if err != nil {
		return modelRef{}, err
	}
	models := slices.DeleteFunc(inventory.Models, func(row map[string]any) bool {
		kind := text(row["type"])
		return (kind != "" && kind != "chat") || row["enabled"] == false
	})
	configured := parseModel(cfg["model"])
	if slices.ContainsFunc(models, func(row map[string]any) bool {
		return row["providerID"] == configured.provider && row["id"] == configured.model
	}) {
		// The default is a catalog model. An explicit request is needed to select a variant.
		configured.variant = ""
		return configured, nil
	}
	if recent != nil && slices.ContainsFunc(models, func(row map[string]any) bool {
		return row["providerID"] == recent.ProviderID && row["id"] == recent.ID
	}) {
		return modelRef{provider: recent.ProviderID, model: recent.ID}, nil
	}
	for _, row := range models {
		capabilities := object(row["capabilities"])
		if textModality(capabilities["input"]) && textModality(capabilities["output"]) {
			return modelRef{provider: text(row["providerID"]), model: text(row["id"])}, nil
		}
	}
	return modelRef{}, ErrNoTextModel
}

func textModality(raw any) bool {
	modalities, _ := raw.([]string)
	return len(modalities) == 0 || slices.ContainsFunc(modalities, func(value string) bool {
		return strings.HasPrefix(value, "text")
	})
}
