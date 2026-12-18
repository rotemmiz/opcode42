package oauth

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type tokenTransport func(*http.Request) (*http.Response, error)

func (transport tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestRefreshCodexRotatesTokensAndKeepsMethod(t *testing.T) {
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"fixture-new-account"}}`))
	for _, method := range []string{"chatgpt-browser", "chatgpt-headless"} {
		t.Run(method, func(t *testing.T) {
			client := &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
				if err := req.ParseForm(); err != nil {
					return nil, err
				}
				if req.Method != http.MethodPost || req.URL.String() != codexTokenURL ||
					req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
					req.PostForm.Get("grant_type") != "refresh_token" || req.PostForm.Get("refresh_token") != "fixture-old-refresh" ||
					req.PostForm.Get("client_id") != codexClientID {
					return nil, fmt.Errorf("invalid Codex refresh request")
				}
				body := fmt.Sprintf(`{"id_token":"header.%s.signature","access_token":"fixture-new-access",
					"refresh_token":"fixture-new-refresh","expires_in":900}`, claims)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			previous := json.RawMessage(fmt.Sprintf(`{"type":"oauth","methodID":%q,"access":"fixture-old-access",
				"refresh":"fixture-old-refresh","expires":1,"metadata":{"accountID":"fixture-old-account"}}`, method))
			before := time.Now().Add(900 * time.Second).UnixMilli()
			raw, err := refreshCodex(t.Context(), client, previous)
			if err != nil {
				t.Fatal(err)
			}
			var rotated codexCredential
			if err := json.Unmarshal(raw, &rotated); err != nil {
				t.Fatal(err)
			}
			if rotated.MethodID != method || rotated.Access != "fixture-new-access" || rotated.Refresh != "fixture-new-refresh" ||
				rotated.Metadata["accountID"] != "fixture-new-account" || rotated.Expires < before ||
				rotated.Expires > time.Now().Add(900*time.Second).UnixMilli() {
				t.Fatal("refresh lost the method, account, rotated tokens, or lifetime")
			}
		})
	}
}

func TestRefreshCodexKeepsRefreshTokenAndAccountWhenOmitted(t *testing.T) {
	previous := json.RawMessage(`{"type":"oauth","methodID":"chatgpt-browser","access":"fixture-old-access",
		"refresh":"fixture-retained-refresh","expires":1,"metadata":{"accountID":"fixture-retained-account"}}`)
	t.Run("successful", func(t *testing.T) {
		client := &http.Client{Transport: tokenTransport(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK,
				Body: io.NopCloser(strings.NewReader(`{"access_token":"fixture-new-access"}`))}, nil
		})}
		before := time.Now().Add(time.Hour).UnixMilli()
		raw, err := refreshCodex(t.Context(), client, previous)
		if err != nil {
			t.Fatal(err)
		}
		var rotated codexCredential
		if err := json.Unmarshal(raw, &rotated); err != nil {
			t.Fatal(err)
		}
		if rotated.Refresh != "fixture-retained-refresh" || rotated.Metadata["accountID"] != "fixture-retained-account" ||
			rotated.Expires < before {
			t.Fatal("missing response values lost the stored refresh token, account, or default lifetime")
		}
	})
	t.Run("rejected", func(t *testing.T) {
		client := &http.Client{Transport: tokenTransport(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadRequest,
				Body: io.NopCloser(strings.NewReader("fixture-retained-refresh"))}, nil
		})}
		raw, err := refreshCodex(t.Context(), client, previous)
		if raw != nil || err == nil || strings.Contains(err.Error(), "fixture-retained-refresh") {
			t.Fatal("refresh failure returned data or exposed the token")
		}
	})
}
