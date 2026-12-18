package serverv2

import (
	"errors"
	"net/http"
	"strings"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type generationRoutes struct {
	provider *v2provider.Resolver
	sessions *session.Store
}

func (routes generationRoutes) text(w http.ResponseWriter, r *http.Request) {
	if !acceptJSON(w, r) {
		return
	}
	value, ok := readV2Payload(w, r, "generateText")
	if !ok {
		return
	}
	var input struct {
		Prompt string              `json:"prompt"`
		Model  *session.V2ModelRef `json:"model"`
	}
	if invalid := decodeSessionWritePayload(value, &input); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	ctx := r.Context()
	var recent *session.V2ModelRef
	if input.Model == nil && routes.sessions != nil {
		var err error
		recent, err = routes.sessions.LatestRootV2Model(ctx)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
	}
	selected, err := routes.provider.ResolveStatelessText(ctx, input.Model, recent)
	if err != nil {
		writeGenerationModelError(w, r, input.Model, err)
		return
	}
	request := llm.Request{
		Model: selected.WireModelID, Messages: []llm.ModelMessage{textMessage(llm.RoleUser, input.Prompt)},
		Headers:     map[string]string{"x-opencode-session": id.Descending(id.Session)},
		Temperature: selected.Temperature, TopP: selected.TopP,
	}
	result, err := retryProvider(ctx, retryStateless, func() (llm.Completion, error) {
		return llm.CollectCompletion(ctx, selected.Provider, &request, nil)
	})
	if err != nil {
		writeGenerationProviderError(w, selected.ProviderID, err)
		return
	}
	writeJSON(w, http.StatusOK, dataResponse[map[string]string]{map[string]string{"text": result.Text}})
}

func writeGenerationModelError(w http.ResponseWriter, r *http.Request, requested *session.V2ModelRef, err error) {
	var model v2provider.GenerationModelError
	var variant v2provider.ModelRouteError
	var compaction v2provider.UnsupportedCompactionError
	var configuration v2provider.GenerationConfigurationError
	switch {
	case errors.As(err, &model):
		result := struct {
			apiError
			ProviderID string `json:"providerID"`
			ModelID    string `json:"modelID"`
			Capability string `json:"capability,omitempty"`
		}{apiError{"ModelNotFoundError", err.Error()}, model.Ref.ProviderID, model.Ref.ID, ""}
		status := http.StatusNotFound
		if model.Type != "" || model.Package != "" {
			result.Tag, result.Capability = "UnsupportedModelError", model.Capability
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, result)
	case errors.Is(err, v2provider.ErrNoTextModel):
		writeJSON(w, http.StatusServiceUnavailable,
			apiError{"ServiceUnavailableError", "No model specified and no supported model is available"})
	case errors.As(err, &variant) && requested != nil:
		writeGenerationInputError(w, "model.variant", err.Error())
	case requested != nil && (errors.As(err, &compaction) || errors.As(err, &configuration)):
		writeGenerationInputError(w, "model", err.Error())
	default:
		writeUnexpected(w, r, err)
	}
}

func writeGenerationInputError(w http.ResponseWriter, field, message string) {
	writeJSON(w, http.StatusBadRequest, struct {
		apiError
		Field string `json:"field,omitempty"`
	}{apiError{"InvalidRequestError", message}, field})
}

func writeGenerationProviderError(w http.ResponseWriter, provider string, err error) {
	var failure llm.ProviderHTTPError
	result := struct {
		apiError
		ProviderID string `json:"providerID"`
		Reason     string `json:"reason"`
		Status     int    `json:"status,omitempty"`
		RetryAfter int64  `json:"retryAfterMs,omitempty"`
	}{apiError: apiError{"ProviderRequestError", err.Error()}, ProviderID: provider, Reason: "provider"}
	if errors.As(err, &failure) {
		result.Status = failure.Status
		code := strings.ToLower(failure.Code)
		switch {
		case code == "content_filter" || code == "content_policy_violation" || code == "moderation_blocked":
			result.Reason = "content_filter"
		case failure.Status == 401 || failure.Status == 403 || code == "authentication_error" || code == "invalid_api_key":
			result.Reason = "authentication"
		case failure.Status == 402 || failure.Status == 429 || strings.Contains(code, "rate_limit") || providerQuotaExceeded(code):
			result.Reason = "rate_limit"
		case failure.Status == 503 || failure.Status == 529:
			result.Reason = "overloaded"
		case failure.Status >= 400 && failure.Status < 500 && failure.Status != 408 && failure.Status != 409:
			result.Reason = "invalid_request"
		}
		if result.Reason == "rate_limit" || result.Reason == "overloaded" || result.Reason == "provider" {
			result.RetryAfter = failure.RetryAfter.Milliseconds()
		}
	}
	writeJSON(w, http.StatusBadGateway, result)
}
