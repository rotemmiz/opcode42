package serverv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
	"github.com/rotemmiz/opcode42/internal/engine/provider/openai"
	"github.com/rotemmiz/opcode42/internal/httptransport"
	"github.com/rotemmiz/opcode42/internal/opencodeconsole"
)

type voiceInput struct {
	Model     string         `json:"model"`
	Session   map[string]any `json:"session"`
	Transport struct {
		Type string   `json:"type"`
		SDP  string   `json:"sdp"`
		DCID *float64 `json:"dcid,omitempty"`
	} `json:"transport"`
}

func newVoiceClient() *http.Client {
	return &http.Client{
		Transport:     httptransport.WithSystemTrust(),
		Timeout:       60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (routes voiceRoutes) connect(ctx context.Context, input voiceInput, offer voiceOffer,
	credential opencodeconsole.Credential,
) (map[string]any, error) {
	session := map[string]any{}
	maps.Copy(session, input.Session)
	session["model"] = offer.wireID
	options := openai.Options{BaseURL: offer.baseURL, APIKey: credential.Key, HTTPClient: routes.client}
	if offer.Provider == "opencode" {
		if credential.Type == "oauth" {
			options.APIKey = credential.Access
		}
		if org, ok := credential.Metadata["orgID"].(string); ok {
			options.Headers = map[string]string{"x-opencode-org-id": org}
		}
	}
	invalidResponse := fmt.Errorf("%s returned an invalid response", offer.engine.id)
	switch offer.engine.id {
	case "openai-live":
		transport := map[string]any{"type": "webrtc", "sdp": input.Transport.SDP}
		if input.Transport.DCID != nil {
			transport["dcid"] = *input.Transport.DCID
		}
		body, err := openai.New(options).PostJSON(ctx, "/live/sessions", map[string]any{
			"session": session, "transport": transport,
		})
		if err != nil {
			return nil, err
		}
		var result struct{ Transport struct{ SDP *string } }
		if json.Unmarshal(body, &result) != nil || result.Transport.SDP == nil {
			return nil, invalidResponse
		}
		return map[string]any{"type": "webrtc", "sdp": *result.Transport.SDP}, nil
	case "openai-realtime", "xai-realtime":
		client := openai.New(options)
		if input.Transport.Type == "webrtc" {
			return connectVoiceRTC(ctx, client, input.Transport.SDP, input.Transport.DCID, session)
		}
		expires := map[string]any{"seconds": 60}
		request := map[string]any{"expires_after": expires}
		if offer.engine.id == "openai-realtime" {
			expires["anchor"] = "created_at"
			request["session"] = session
		}
		body, err := client.PostJSON(ctx, "/realtime/client_secrets", request)
		if err != nil {
			return nil, err
		}
		var secret struct {
			Value     *string  `json:"value"`
			ExpiresAt *float64 `json:"expires_at"`
		}
		if json.Unmarshal(body, &secret) != nil || secret.Value == nil || secret.ExpiresAt == nil {
			return nil, invalidResponse
		}
		endpoint := "wss:" + strings.TrimPrefix(offer.baseURL, "https:") + "/realtime?model=" + url.QueryEscape(offer.wireID)
		return websocketVoice(endpoint, *secret.Value, *secret.ExpiresAt), nil
	case "gemini-live":
		options.Headers, options.APIKey = map[string]string{"x-goog-api-key": options.APIKey}, ""
		now := time.Now().UTC()
		expires := now.Add(time.Minute)
		session["model"] = "models/" + offer.wireID
		const timestamp = "2006-01-02T15:04:05.000Z"
		body, err := openai.New(options).PostJSON(ctx, "/auth_tokens", map[string]any{
			"uses": 1, "expireTime": now.Add(30 * time.Minute).Format(timestamp),
			"newSessionExpireTime": expires.Format(timestamp), "bidiGenerateContentSetup": session,
		})
		if err != nil {
			return nil, err
		}
		var secret struct{ Name *string }
		if json.Unmarshal(body, &secret) != nil || secret.Name == nil {
			return nil, invalidResponse
		}
		const endpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContentConstrained"
		return websocketVoice(endpoint, *secret.Name, float64(expires.Unix())), nil
	}
	return nil, errors.New("unsupported voice engine")
}

func connectVoiceRTC(ctx context.Context, client *openai.Client, sdp string,
	dcid *float64, session map[string]any,
) (map[string]any, error) {
	raw, err := json.Marshal(session)
	if err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	body := multipart.NewWriter(&buffer)
	for _, field := range []struct{ name, value string }{{"sdp", sdp}, {"session", string(raw)}} {
		if err := body.WriteField(field.name, field.value); err != nil {
			return nil, err
		}
	}
	if err := body.Close(); err != nil {
		return nil, err
	}
	route := "/realtime/calls"
	if dcid != nil {
		route += "?dcid=" + strconv.FormatFloat(*dcid, 'f', -1, 64)
	}
	reply, _, err := client.PostMedia(ctx, route, body.FormDataContentType(), buffer.Bytes())
	if err != nil {
		return nil, err
	}
	return map[string]any{"type": "webrtc", "sdp": string(reply)}, nil
}

func websocketVoice(endpoint, token string, expiresAt float64) map[string]any {
	return map[string]any{"type": "websocket", "url": endpoint, "token": token, "expiresAt": expiresAt}
}

func writeVoiceError(w http.ResponseWriter, offer voiceOffer, err error) {
	var failure llm.ProviderHTTPError
	if errors.As(err, &failure) {
		code := strings.ToLower(failure.Code)
		switch {
		case failure.Status == 401 || failure.Status == 403 || code == "invalid_api_key" || code == "authentication_error":
		case failure.Status == 402 || failure.Status == 429 || strings.Contains(code, "rate_limit") || providerQuotaExceeded(code):
		case failure.Status == 408 || failure.Status == 409:
		case code == "content_filter" || code == "content_policy_violation" || code == "moderation_blocked":
		case failure.Status >= 400 && failure.Status < 500:
			writeGenerationInputError(w, "", failure.Message)
			return
		}
	}
	writeServiceUnavailable(w, offer.Provider, err.Error())
}
