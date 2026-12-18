package serverv2

import (
	"errors"
	"net/http"

	"github.com/rotemmiz/opcode42/internal/engine/provider/decision"
	"github.com/rotemmiz/opcode42/internal/session"
)

func (routes generationRoutes) decisions(w http.ResponseWriter, r *http.Request) {
	if !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "generateDecisions")
	if !ok {
		return
	}
	var input struct {
		Model session.V2ModelRef `json:"model"`
		decision.Input
	}
	if invalid := decodeSessionWritePayload(value, &input); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	names := make(map[string]bool, len(input.Questions))
	for _, question := range input.Questions {
		if names[question.Name] {
			writeGenerationInputError(w, "questions", "Decision question names must be unique")
			return
		}
		names[question.Name] = true
	}
	ctx := r.Context()
	selected, err := routes.provider.ResolveStatelessDecision(ctx, input.Model)
	if err != nil {
		writeGenerationModelError(w, r, &input.Model, err)
		return
	}
	result, err := retryProvider(ctx, retryStateless, func() (decision.Result, error) {
		return selected.Generate(ctx, input.Input)
	})
	var invalid decision.InvalidInput
	switch {
	case errors.As(err, &invalid):
		writeGenerationInputError(w, "", err.Error())
	case err != nil:
		writeGenerationProviderError(w, input.Model.ProviderID, err)
	default:
		writeJSON(w, http.StatusOK, dataResponse[decision.Result]{result})
	}
}
