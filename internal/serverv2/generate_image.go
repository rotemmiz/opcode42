package serverv2

import (
	"errors"
	"net/http"

	"github.com/rotemmiz/opcode42/internal/engine/provider/imagegen"
	"github.com/rotemmiz/opcode42/internal/session"
)

func (routes generationRoutes) image(w http.ResponseWriter, r *http.Request) {
	if !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "generateImage")
	if !ok {
		return
	}
	var input struct {
		Model session.V2ModelRef `json:"model"`
		imagegen.Input
	}
	if invalid := decodeSessionWritePayload(value, &input); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	ctx := r.Context()
	selected, err := routes.provider.ResolveStatelessImage(ctx, input.Model)
	if err != nil {
		writeGenerationModelError(w, r, &input.Model, err)
		return
	}
	generated, err := retryProvider(ctx, retryStateless, func() (imagegen.Generation, error) {
		return selected.Generate(ctx, input.Input)
	})
	if err != nil {
		var invalid imagegen.InvalidInput
		if errors.As(err, &invalid) {
			writeGenerationInputError(w, "", err.Error())
		} else {
			writeGenerationProviderError(w, input.Model.ProviderID, err)
		}
		return
	}
	result, err := selected.Materialize(ctx, generated)
	if err != nil {
		writeGenerationProviderError(w, input.Model.ProviderID, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[imagegen.Result]{result})
}
