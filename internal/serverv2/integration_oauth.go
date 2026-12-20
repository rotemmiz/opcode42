package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/pluginbridge"
	"github.com/rotemmiz/opcode42/internal/v2provider"
)

type oauthAuthorization struct {
	Mode         string `json:"mode"`
	URL          string `json:"url"`
	Instructions string `json:"instructions"`
	Paste        bool   `json:"paste,omitempty"`
}

type oauthStart struct {
	oauthAuthorization
	Expires *int64 `json:"expiresAt"`
	Failure string `json:"failure"`
}

type oauthCompletion struct {
	code string
	done chan error
}

type oauthResult struct {
	Value   json.RawMessage `json:"value"`
	Label   *string         `json:"label"`
	Failure string          `json:"failure"`
}

type oauthDriver struct {
	await  func(context.Context, *string) oauthResult
	submit func(context.Context, string) (string, error)
	close  func()
}

type oauthSignIn struct {
	driver     oauthDriver
	auth       oauthAuthorization
	manual     chan oauthCompletion
	completing bool
}

func (attempts *integrationAttempts) connectOAuth(w http.ResponseWriter, r *http.Request) {
	integrationID, ok := catalogPathID(w, r, "integrationID")
	if !ok || !validLocationQuery(w, r) {
		return
	}
	var payload struct {
		MethodID string         `json:"methodID"`
		Label    *string        `json:"label"`
		Answer   map[string]any `json:"answer"`
	}
	if !decodeMutation(w, r, "oauthStart", &payload) {
		return
	}
	location, directory, ok := catalogLocation(w, r, attempts.routes.cwd)
	if !ok {
		return
	}
	registry, ok := attempts.routes.connectCatalog(w, r, directory, integrationID)
	if !ok {
		return
	}
	entry := registry.entries[integrationID]
	index := slices.IndexFunc(entry.Methods, func(method v2provider.IntegrationMethod) bool {
		return method.Type == "oauth" && method.ID == payload.MethodID
	})
	if index == -1 {
		writeUnexpected(w, r, errors.New("OAuth method not found"))
		return
	}
	if reason := integrationAnswerError(entry.Methods[index].Form, "oauth", payload.Answer); reason != "" {
		writeIntegrationAuthorization(w, reason)
		return
	}
	if payload.Answer == nil {
		payload.Answer = map[string]any{}
	}
	attemptID := id.Ascending("con")
	for _, worker := range slices.Backward(registry.workers) {
		if !worker.EditsIntegrations() {
			continue
		}
		raw, err := worker.Call(r.Context(), "integration.oauth.start", map[string]any{
			"attemptID": attemptID, "integrationID": integrationID, "methodID": payload.MethodID,
			"answer": payload.Answer, "explicitLabel": payload.Label != nil,
		})
		if err != nil {
			closePluginOAuth(worker, attemptID)
			writeUnexpected(w, r, err)
			return
		}
		var authorization *oauthStart
		if err := json.Unmarshal(raw, &authorization); err != nil {
			closePluginOAuth(worker, attemptID)
			writeUnexpected(w, r, errors.New("invalid plugin OAuth authorization"))
			return
		}
		if authorization == nil {
			continue
		}
		if authorization.Failure != "" {
			writeUnexpected(w, r, errors.New("plugin OAuth authorization failed"))
			return
		}
		attempts.startOAuth(w, r, location, directory, attemptID, entry, payload.Label, pluginOAuthDriver(worker, attemptID), authorization)
		return
	}
	var driver oauthDriver
	var authorization *oauthStart
	var err error
	switch integrationID {
	case "openai":
		driver, authorization, err = codexOAuth(r.Context(), payload.MethodID)
	case "opencode":
		driver, authorization, err = consoleOAuth(r.Context(), payload.MethodID, payload.Answer)
	}
	if err != nil {
		writeIntegrationAuthorization(w, err.Error())
		return
	}
	if authorization != nil {
		attempts.startOAuth(w, r, location, directory, attemptID, entry, payload.Label, driver, authorization)
		return
	}
	writeUnexpected(w, r, errors.New("OAuth connector not registered"))
}

func (attempts *integrationAttempts) startOAuth(w http.ResponseWriter, r *http.Request, location sessionLocation,
	directory, attemptID string, entry v2provider.Integration, label *string,
	driver oauthDriver, authorization *oauthStart,
) {
	switch authorization.Mode {
	case "auto", "code":
	default:
		driver.close()
		writeUnexpected(w, r, errors.New("invalid OAuth authorization mode"))
		return
	}
	oauth := &oauthSignIn{
		driver: driver, auth: authorization.oauthAuthorization, manual: make(chan oauthCompletion, 1),
	}
	attempt := &integrationAttempt{kind: "OAuth", directory: directory, integration: entry, oauth: oauth}
	start, err := attempts.start(attemptID, attempt, authorization.Expires, func(ctx context.Context) {
		defer driver.close()
		if oauth.auth.Mode == "auto" {
			_ = attempts.finishOAuth(ctx, attemptID, attempt, nil, label)
			return
		}
		select {
		case completion := <-oauth.manual:
			completion.done <- attempts.finishOAuth(ctx, attemptID, attempt, &completion.code, label)
		case <-ctx.Done():
			_ = attempts.settle(ctx, attemptID, attempt, nil, "", nil)
			select {
			case completion := <-oauth.manual:
				completion.done <- nil
			default:
			}
		}
	})
	if err != nil {
		driver.close()
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, struct {
		integrationAttemptStart
		oauthAuthorization
	}{start, authorization.oauthAuthorization}})
}

func closePluginOAuth(worker *pluginbridge.V2Plugin, attemptID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = worker.Call(ctx, "integration.oauth.close", map[string]string{"attemptID": attemptID})
}

func (attempts *integrationAttempts) finishOAuth(ctx context.Context, attemptID string, attempt *integrationAttempt,
	code, label *string,
) error {
	result := attempt.oauth.driver.await(ctx, code)
	if ctx.Err() != nil {
		return attempts.settle(ctx, attemptID, attempt, nil, "", nil)
	}
	if result.Failure == "" && !validOAuthCredential(result.Value) {
		result.Failure = "Invalid OAuth credential"
	}
	if label == nil {
		label = result.Label
	}
	err := attempts.settle(ctx, attemptID, attempt, result.Value, result.Failure, label)
	if err != nil {
		return err
	}
	if result.Failure != "" {
		return errors.New("OAuth callback failed")
	}
	return nil
}

func validOAuthCredential(raw json.RawMessage) bool {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	return err == nil && sessionWriteSchema("Credential.OAuth").Validate(value) == nil
}

func (attempts *integrationAttempts) completeOAuth(w http.ResponseWriter, r *http.Request) {
	integrationID, attemptID, ok := integrationAttemptPath(w, r)
	if !ok {
		return
	}
	var payload struct {
		Code *string `json:"code"`
	}
	if !decodeMutation(w, r, "oauthComplete", &payload) {
		return
	}
	_, directory, ok := catalogLocation(w, r, attempts.routes.cwd)
	if !ok || !attempts.routes.exists(w, r, directory, integrationID) {
		return
	}

	attempts.mu.Lock()
	attempt := attempts.find("OAuth", directory, integrationID, attemptID)
	if attempt == nil {
		attempts.mu.Unlock()
		writeAttemptNotFound(w, "OAuth", integrationID, attemptID)
		return
	}
	if attempt.status.Status != "pending" {
		attempts.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	oauth := attempt.oauth
	if oauth.auth.Mode == "auto" && oauth.auth.Paste && payload.Code != nil {
		attempts.mu.Unlock()
		releaseLocation(r.Context())
		failure, err := oauth.driver.submit(r.Context(), *payload.Code)
		switch {
		case err != nil:
			writeUnexpected(w, r, err)
		case failure != "":
			writeIntegrationAuthorization(w, failure)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	if oauth.auth.Mode == "code" && payload.Code == nil {
		attempts.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, invalidRequestError{
			apiError: apiError{Tag: "InvalidRequestError", Message: "Authorization code is required"},
			Kind:     "integration_code_required",
		})
		return
	}
	if oauth.auth.Mode == "auto" || oauth.completing {
		attempts.mu.Unlock()
		writeUnexpected(w, r, errors.New("OAuth attempt already completing"))
		return
	}
	oauth.completing = true
	completion := oauthCompletion{code: *payload.Code, done: make(chan error, 1)}
	oauth.manual <- completion
	attempts.mu.Unlock()
	releaseLocation(r.Context())
	select {
	case err := <-completion.done:
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
	case <-r.Context().Done():
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func pluginOAuthDriver(worker *pluginbridge.V2Plugin, attemptID string) oauthDriver {
	return oauthDriver{
		await: func(ctx context.Context, code *string) oauthResult {
			raw, err := worker.AwaitOAuth(ctx, attemptID, code)
			var result oauthResult
			if err != nil || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &result) != nil {
				return oauthResult{Failure: "Authentication failed"}
			}
			return result
		},
		submit: func(ctx context.Context, code string) (string, error) {
			raw, err := worker.Call(ctx, "integration.oauth.submit", map[string]string{"attemptID": attemptID, "code": code})
			if err != nil {
				return "", err
			}
			var result struct {
				Failure string `json:"failure"`
			}
			if err := json.Unmarshal(raw, &result); err != nil {
				return "", errors.New("invalid OAuth submit result")
			}
			return result.Failure, nil
		},
		close: func() { closePluginOAuth(worker, attemptID) },
	}
}
