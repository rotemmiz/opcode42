package oauth

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestCodexBrowserExchangesFirstAuthorizationCode(t *testing.T) {
	for _, via := range []string{"browser", "paste"} {
		t.Run(via, func(t *testing.T) {
			flow, err := startCodexBrowser(t.Context(), 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(flow.Close)

			auth, err := url.Parse(flow.URL)
			if err != nil {
				t.Fatal(err)
			}
			query := auth.Query()
			callback := query.Get("redirect_uri") + "?" + url.Values{
				"state": {query.Get("state")}, "code": {"fixture-first"},
			}.Encode()
			if via == "paste" {
				if reason := flow.Submit("  " + callback + "  "); reason != "" {
					t.Fatal(reason)
				}
			} else {
				resp, err := http.Get(callback)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Authorization successful") {
					t.Fatalf("unexpected browser response, status %d, read error %v", resp.StatusCode, err)
				}
			}
			if reason := flow.Submit(strings.Replace(callback, "fixture-first", "fixture-replay", 1)); reason != "" {
				t.Fatal(reason)
			}

			client := &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
				if err := req.ParseForm(); err != nil {
					return nil, err
				}
				form := req.PostForm
				hash := sha256.Sum256([]byte(form.Get("code_verifier")))
				if req.Method != http.MethodPost || req.URL.String() != codexTokenURL ||
					len(form) != 5 || form.Get("grant_type") != "authorization_code" ||
					form.Get("client_id") != codexClientID || form.Get("code") != "fixture-first" ||
					form.Get("redirect_uri") != query.Get("redirect_uri") ||
					query.Get("code_challenge_method") != "S256" || base64URL(hash[:]) != query.Get("code_challenge") {
					return nil, errors.New("unexpected code exchange request")
				}
				claims := base64URL([]byte(`{"chatgpt_account_id":"fixture-account"}`))
				body := `{"access_token":"fixture-access","refresh_token":"fixture-refresh","id_token":"header.` + claims + `.signature"}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			raw, err := flow.await(t.Context(), client)
			if err != nil {
				t.Fatal(err)
			}
			var result codexCredential
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Fatal(err)
			}
			if result.Type != "oauth" || result.MethodID != "chatgpt-browser" ||
				result.Access != "fixture-access" || result.Refresh != "fixture-refresh" || result.Metadata["accountID"] != "fixture-account" {
				t.Fatal("exchange lost credentials or account metadata")
			}
		})
	}
}

func TestCodexBrowserFallsBackWhenCallbackPortIsInUse(t *testing.T) {
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = occupied.Close() })
	port := occupied.Addr().(*net.TCPAddr).Port
	flow, err := startCodexBrowser(t.Context(), port, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(flow.Close)
	redirect, err := url.Parse(flow.redirect)
	if err != nil {
		t.Fatal(err)
	}
	if redirect.Port() == strconv.Itoa(port) {
		t.Fatal("authorization advertised the occupied port")
	}
}
