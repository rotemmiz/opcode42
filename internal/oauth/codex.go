package oauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The public OpenCode client and token endpoint used by its legacy Codex sign-ins.
const (
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexIssuer   = "https://auth.openai.com"
	codexTokenURL = codexIssuer + "/oauth/token"

	CodexBrowserMethod = "chatgpt-browser"
	CodexDeviceMethod  = "chatgpt-headless"
)

var codexTokenClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type codexCredential struct {
	Type     string         `json:"type"`
	MethodID string         `json:"methodID"`
	Access   string         `json:"access"`
	Refresh  string         `json:"refresh"`
	Expires  int64          `json:"expires"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// IsCodexMethod identifies the browser and device sign-ins for the Codex backend.
func IsCodexMethod(method string) bool {
	return method == CodexBrowserMethod || method == CodexDeviceMethod
}

// RefreshCodex renews the access token for a selected native Codex credential.
func RefreshCodex(ctx context.Context, previous json.RawMessage) (json.RawMessage, error) {
	return refreshCodex(ctx, codexTokenClient, previous)
}

func refreshCodex(ctx context.Context, client *http.Client, previous json.RawMessage) (json.RawMessage, error) {
	var value codexCredential
	if err := json.Unmarshal(previous, &value); err != nil || value.Type != "oauth" ||
		!IsCodexMethod(value.MethodID) || value.Refresh == "" {
		return nil, errors.New("codex credential is missing refresh information")
	}
	return requestCodexCredential(ctx, client, value, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {value.Refresh},
	})
}

func exchangeCodexCode(ctx context.Context, client *http.Client, method, code, redirect, verifier string) (json.RawMessage, error) {
	return requestCodexCredential(ctx, client, codexCredential{Type: "oauth", MethodID: method}, url.Values{
		"grant_type": {"authorization_code"}, "redirect_uri": {redirect}, "code": {code}, "code_verifier": {verifier},
	})
}

func requestCodexCredential(ctx context.Context, client *http.Client, value codexCredential, form url.Values) (json.RawMessage, error) {
	form.Set("client_id", codexClientID)
	resp, err := postTokenForm(ctx, client, codexTokenURL, form)
	if err != nil {
		return nil, fmt.Errorf("codex token request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Request failed: %d", resp.StatusCode) //nolint:staticcheck // OpenCode reports this text in the OAuth attempt.
	}
	var tokens tokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tokens); err != nil || tokens.AccessToken == "" {
		return nil, errors.New("invalid Codex token response")
	}
	value.Access = tokens.AccessToken
	if tokens.RefreshToken != "" {
		value.Refresh = tokens.RefreshToken
	}
	if value.Refresh == "" {
		return nil, errors.New("invalid Codex token response")
	}
	expiresIn := int64(3600)
	if tokens.ExpiresIn != nil {
		expiresIn = *tokens.ExpiresIn
	}
	now := time.Now().UnixMilli()
	const maxSafeMillis = 1<<53 - 1
	if expiresIn < 0 || expiresIn > (maxSafeMillis-now)/1000 {
		return nil, errors.New("invalid Codex token lifetime")
	}
	value.Expires = now + expiresIn*1000
	if account := codexAccountID(tokens.IDToken, tokens.AccessToken); account != "" {
		value.Metadata = map[string]any{"accountID": account}
	}
	return json.Marshal(value)
}

func codexAccountID(tokens ...string) string {
	for _, token := range tokens {
		parts := strings.SplitN(token, ".", 3)
		if len(parts) != 3 {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			continue
		}
		var claims struct {
			AccountID string `json:"chatgpt_account_id"`
			Auth      struct {
				AccountID string `json:"chatgpt_account_id"`
			} `json:"https://api.openai.com/auth"`
			Organizations []struct{ ID string } `json:"organizations"`
		}
		if err := json.Unmarshal(raw, &claims); err != nil {
			continue
		}
		switch {
		case claims.AccountID != "":
			return claims.AccountID
		case claims.Auth.AccountID != "":
			return claims.Auth.AccountID
		case len(claims.Organizations) > 0 && claims.Organizations[0].ID != "":
			return claims.Organizations[0].ID
		}
	}
	return ""
}
