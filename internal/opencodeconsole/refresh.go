package opencodeconsole

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

const clientID = "opencode-cli"

// DeviceMethod is the Console's integration method for device sign-in.
const DeviceMethod = "device"

type deviceToken struct {
	Access  *string  `json:"access_token"`
	Refresh *string  `json:"refresh_token"`
	Expires *float64 `json:"expires_in"`
	OrgID   *string  `json:"org_id"`
	Error   string   `json:"error"`
}

func (token deviceToken) apply(credential *Credential) error {
	if token.Access == nil || token.Refresh == nil || token.Expires == nil {
		return errors.New("invalid OpenCode Console token response")
	}
	credential.Access, credential.Refresh = *token.Access, *token.Refresh
	credential.Expires = time.Now().UnixMilli() + int64(*token.Expires*1000)
	return nil
}

// Refresh rotates an OpenCode Console device credential.
func Refresh(ctx context.Context, previous json.RawMessage) (json.RawMessage, error) {
	var value Credential
	if err := json.Unmarshal(previous, &value); err != nil {
		return nil, err
	}
	server, err := value.server()
	if err != nil {
		return nil, err
	}
	response, err := postDevice(ctx, server+"/auth/device/token", map[string]string{
		"grant_type": "refresh_token", "refresh_token": value.Refresh, "client_id": clientID,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusBadRequest {
		var problem struct{ Error string }
		if decodeJSON(response, &problem) == nil && problem.Error == "invalid_grant" {
			const reconnect = "Reconnect OpenCode Console to continue."
			return nil, errors.New(reconnect) //nolint:staticcheck // Stock reports this sentence verbatim.
		}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, statusError(response)
	}
	var token deviceToken
	if err := decodeJSON(response, &token); err != nil {
		return nil, err
	}
	if err := token.apply(&value); err != nil {
		return nil, err
	}
	if token.OrgID != nil {
		if value.Metadata == nil {
			value.Metadata = make(map[string]any)
		}
		if _, ok := value.Metadata["orgName"].(string); value.Metadata["orgID"] != *token.OrgID || !ok {
			value.Metadata["orgName"] = *token.OrgID
		}
		value.Metadata["orgID"] = *token.OrgID
	}
	return json.Marshal(value)
}
