package serverv2

import (
	"context"
	"encoding/json"

	nativeoauth "github.com/rotemmiz/opcode42/internal/oauth"
)

func codexOAuth(ctx context.Context, method string) (oauthDriver, *oauthStart, error) {
	driver := oauthDriver{close: func() {}}
	authorization := oauthStart{oauthAuthorization: oauthAuthorization{Mode: "auto"}}

	var await func(context.Context) (json.RawMessage, error)
	switch method {
	case nativeoauth.CodexBrowserMethod:
		flow, err := nativeoauth.StartCodexBrowser(ctx)
		if err != nil {
			return oauthDriver{}, nil, err
		}
		authorization.URL = flow.URL
		authorization.Instructions = "Complete authorization in your browser. This window will close automatically."
		authorization.Paste = true
		await = flow.Await
		driver.submit = func(_ context.Context, code string) (string, error) { return flow.Submit(code), nil }
		driver.close = flow.Close
	case nativeoauth.CodexDeviceMethod:
		flow, err := nativeoauth.StartCodexDevice(ctx)
		if err != nil {
			return oauthDriver{}, nil, err
		}
		authorization.URL = flow.URL
		authorization.Instructions = "Enter code: " + flow.UserCode
		await = flow.Await
	default:
		return oauthDriver{}, nil, nil
	}
	driver.await = func(ctx context.Context, _ *string) oauthResult {
		raw, err := await(ctx)
		if err != nil {
			return oauthResult{Failure: err.Error()}
		}
		return oauthResult{Value: raw}
	}
	return driver, &authorization, nil
}
