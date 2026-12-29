package v2provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/session"
)

// HasSessionImageTool reports whether the location offers any image models.
func (r *Resolver) HasSessionImageTool(ctx context.Context, directory string) bool {
	inventory, _, err := r.sessionMediaModels(ctx, directory, "image")
	return err == nil && len(inventory.Models) != 0
}

// SessionImageModel selects the explicit model, the configured default, or the
// newest compatible image model, preferring the chat provider.
func (r *Resolver) SessionImageModel(ctx context.Context, directory, chatProvider, requested string, editing bool) (session.V2ModelRef, string, error) {
	inventory, preferred, err := r.sessionMediaModels(ctx, directory, "image")
	if err != nil {
		return session.V2ModelRef{}, "", err
	}
	if requested != "" {
		ref := parseModel(requested)
		if ref.provider == "" {
			return session.V2ModelRef{}, "", fmt.Errorf("invalid model %q; use providerID/modelID or providerID/modelID#variant", requested)
		}
		if problem := imageModelProblem(inventory.Models, ref, editing); problem != "" {
			return session.V2ModelRef{}, "", fmt.Errorf("model %q %s", requested, problem)
		}
		return ref.sessionRef(), "", nil
	}
	var note string
	if preferred.provider != "" {
		problem := imageModelProblem(inventory.Models, preferred, editing)
		if problem == "" {
			return preferred.sessionRef(), "", nil
		}
		name := preferred.provider + "/" + preferred.model
		if preferred.variant != "" {
			name += "#" + preferred.variant
		}
		note = fmt.Sprintf(" %s %s", name, problem)
	}
	var fallback modelRef
	for _, row := range inventory.Models {
		if editing && !imageInputSupported(row) {
			continue
		}
		ref := parseModel(row)
		if fallback.provider == "" || ref.provider == chatProvider {
			fallback = ref
		}
		if ref.provider == chatProvider {
			break
		}
	}
	if fallback.provider == "" {
		if editing {
			return session.V2ModelRef{}, "", errors.New("none of the available image models accept input images")
		}
		return session.V2ModelRef{}, "", errors.New("no image model is available")
	}
	if note != "" {
		note += fmt.Sprintf("; used %s/%s.", fallback.provider, fallback.model)
	}
	return fallback.sessionRef(), note, nil
}

func imageModelProblem(models []map[string]any, ref modelRef, editing bool) string {
	for _, row := range models {
		id := parseModel(row)
		if id.provider != ref.provider || id.model != ref.model {
			continue
		}
		variants, _ := row["variants"].([]map[string]any)
		if ref.variant != "" && !slices.ContainsFunc(variants, func(v map[string]any) bool { return text(v["id"]) == ref.variant }) {
			return fmt.Sprintf("has no variant %q", ref.variant)
		}
		if editing && !imageInputSupported(row) {
			return "doesn't accept input images"
		}
		return ""
	}
	return "isn't available"
}

func imageInputSupported(row map[string]any) bool {
	input, _ := object(row["capabilities"])["input"].([]string)
	return slices.ContainsFunc(input, func(kind string) bool { return strings.HasPrefix(kind, "image") })
}
