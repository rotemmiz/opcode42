package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCodexDevicePollsAndExchangesApprovedCode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls []time.Time
		exchanges := 0
		client := &http.Client{Transport: tokenTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPost || req.URL.Scheme != "https" || req.URL.Host != "auth.openai.com" {
				return nil, errors.New("unexpected device authorization request")
			}
			switch req.URL.Path {
			case "/api/accounts/deviceauth/usercode":
				if err := checkDevicePayload(req, map[string]string{"client_id": codexClientID}); err != nil {
					return nil, err
				}
				return deviceResponse(http.StatusOK, `{"device_auth_id":"fixture-device","user_code":"FIXTURE","interval":"2"}`)
			case "/api/accounts/deviceauth/token":
				if err := checkDevicePayload(req, map[string]string{"device_auth_id": "fixture-device", "user_code": "FIXTURE"}); err != nil {
					return nil, err
				}
				polls = append(polls, time.Now())
				switch len(polls) {
				case 1:
					return deviceResponse(http.StatusForbidden, "")
				case 2:
					return deviceResponse(http.StatusNotFound, "")
				default:
					return deviceResponse(http.StatusOK, `{"authorization_code":"fixture-code","code_verifier":"fixture-verifier"}`)
				}
			case "/oauth/token":
				exchanges++
				if err := req.ParseForm(); err != nil {
					return nil, err
				}
				if len(req.PostForm) != 5 || req.PostForm.Get("client_id") != codexClientID ||
					req.PostForm.Get("grant_type") != "authorization_code" ||
					req.PostForm.Get("redirect_uri") != codexIssuer+"/deviceauth/callback" ||
					req.PostForm.Get("code") != "fixture-code" || req.PostForm.Get("code_verifier") != "fixture-verifier" {
					return nil, errors.New("unexpected token exchange form")
				}
				return deviceResponse(http.StatusOK, `{"access_token":"fixture-access","refresh_token":"fixture-refresh"}`)
			default:
				return nil, fmt.Errorf("unexpected device request path %s", req.URL.Path)
			}
		})}
		flow, err := startCodexDevice(t.Context(), client)
		if err != nil {
			t.Fatal(err)
		}
		if flow.UserCode != "FIXTURE" || flow.URL != codexIssuer+"/codex/device" {
			t.Fatal("device authorization omitted the URL or user code")
		}
		raw, err := flow.Await(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(polls) != 3 || polls[1].Sub(polls[0]) != 5*time.Second || polls[2].Sub(polls[1]) != 5*time.Second || exchanges != 1 {
			t.Fatalf("unexpected polls or exchanges: %v, %d", polls, exchanges)
		}
		var value codexCredential
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		if value.Type != "oauth" || value.MethodID != CodexDeviceMethod ||
			value.Access != "fixture-access" || value.Refresh != "fixture-refresh" || value.Expires != time.Now().Add(time.Hour).UnixMilli() {
			t.Fatal("device exchange lost the method, tokens, or expiry")
		}
	})
}

func TestCodexDeviceStopsPollingOnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		flow := &CodexDevice{interval: 8 * time.Second, client: &http.Client{
			Transport: tokenTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return deviceResponse(http.StatusForbidden, "")
			}),
		}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if value, err := flow.Await(ctx); value != nil || !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
			t.Fatalf("device poll did not stop at the deadline: %v after %d calls", err, calls)
		}
	})
}

func TestCodexDeviceStopsPollingOnPermanentFailure(t *testing.T) {
	calls := 0
	flow := &CodexDevice{client: &http.Client{
		Transport: tokenTransport(func(*http.Request) (*http.Response, error) {
			calls++
			return deviceResponse(http.StatusTooManyRequests, `{"fixture":"should not be exposed"}`)
		}),
	}}
	if value, err := flow.Await(t.Context()); value != nil || err == nil || err.Error() != "Device authorization failed: 429" || calls != 1 {
		t.Fatalf("unexpected permanent device error: %v after %d calls", err, calls)
	}
}

func checkDevicePayload(req *http.Request, expected map[string]string) error {
	var payload map[string]string
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		return err
	}
	if req.Header.Get("Content-Type") != "application/json" || !reflect.DeepEqual(payload, expected) {
		return errors.New("unexpected device authorization payload")
	}
	return nil
}

func deviceResponse(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}
