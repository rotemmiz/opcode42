package serverv2

import (
	"context"
	"encoding/json"

	"github.com/rotemmiz/opcode42/internal/opencodeconsole"
)

func consoleOAuth(ctx context.Context, method string, answer map[string]any) (oauthDriver, *oauthStart, error) {
	if method != opencodeconsole.DeviceMethod {
		return oauthDriver{}, nil, nil
	}
	server, _ := answer["server"].(string)
	device, err := opencodeconsole.StartDeviceSignIn(ctx, server)
	if err != nil {
		return oauthDriver{}, nil, err
	}
	driver := oauthDriver{close: func() {}, await: func(ctx context.Context, _ *string) oauthResult {
		credential, err := device.Await(ctx)
		if err != nil {
			return oauthResult{Failure: err.Error()}
		}
		raw, err := json.Marshal(credential)
		if err != nil {
			return oauthResult{Failure: err.Error()}
		}
		result := oauthResult{Value: raw}
		if name, ok := credential.Metadata["orgName"].(string); ok {
			result.Label = &name
		}
		return result
	}}
	return driver, &oauthStart{oauthAuthorization: oauthAuthorization{
		Mode: "auto", URL: device.URL, Instructions: "Enter code: " + device.UserCode,
	}}, nil
}
