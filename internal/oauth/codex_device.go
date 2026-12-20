package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const codexDeviceURL = codexIssuer + "/codex/device"

// CodexDevice holds one device authorization and polls until it is approved.
type CodexDevice struct {
	URL      string
	UserCode string
	id       string
	interval time.Duration
	client   *http.Client
}

type codexDeviceCode struct {
	ID       string          `json:"device_auth_id"`
	UserCode string          `json:"user_code"`
	Interval json.RawMessage `json:"interval"`
}

type codexDeviceGrant struct {
	Code     string `json:"authorization_code"`
	Verifier string `json:"code_verifier"`
}

// StartCodexDevice requests a code the user can enter in a browser on any device.
func StartCodexDevice(ctx context.Context) (*CodexDevice, error) {
	return startCodexDevice(ctx, codexTokenClient)
}

func startCodexDevice(ctx context.Context, client *http.Client) (*CodexDevice, error) {
	var code codexDeviceCode
	status, err := postCodexDevice(ctx, client, "/api/accounts/deviceauth/usercode", map[string]string{"client_id": codexClientID}, &code)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("Request failed: %d", status) //nolint:staticcheck // Match OpenCode's OAuth authorization error.
	}
	if code.ID == "" || code.UserCode == "" {
		return nil, errors.New("invalid Codex device code response")
	}
	seconds, err := strconv.ParseInt(strings.Trim(string(code.Interval), `"`), 10, 32)
	if err != nil || seconds == 0 {
		seconds = 5
	}
	// OpenCode adds three seconds to the provider's requested polling interval.
	interval := time.Duration(max(seconds, 1)+3) * time.Second
	return &CodexDevice{URL: codexDeviceURL, UserCode: code.UserCode, id: code.ID, interval: interval, client: client}, nil
}

// Await polls device authorization and exchanges the approved code for a credential.
func (flow *CodexDevice) Await(ctx context.Context) (json.RawMessage, error) {
	payload := map[string]string{"device_auth_id": flow.id, "user_code": flow.UserCode}
	for {
		var grant codexDeviceGrant
		status, err := postCodexDevice(ctx, flow.client, "/api/accounts/deviceauth/token", payload, &grant)
		if err != nil {
			return nil, err
		}
		switch {
		case status >= 200 && status < 300:
			if grant.Code == "" || grant.Verifier == "" {
				return nil, errors.New("invalid Codex device grant")
			}
			return exchangeCodexCode(ctx, flow.client, CodexDeviceMethod, grant.Code, codexIssuer+"/deviceauth/callback", grant.Verifier)
		case status == http.StatusForbidden || status == http.StatusNotFound:
			timer := time.NewTimer(flow.interval)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
		default:
			return nil, fmt.Errorf("Device authorization failed: %d", status) //nolint:staticcheck // Match OpenCode's OAuth attempt status.
		}
	}
}

func postCodexDevice(ctx context.Context, client *http.Client, path string, payload map[string]string, result any) (int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, codexIssuer+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "opcode42")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result)
	}
	return resp.StatusCode, err
}
