package opencodeconsole

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// DeviceSignIn holds the verification URL and user code while Console authorizes the daemon.
type DeviceSignIn struct {
	URL, UserCode string
	server, code  string
	interval      time.Duration
}

// StartDeviceSignIn requests a sign-in code at the chosen Console.
func StartDeviceSignIn(ctx context.Context, server string) (DeviceSignIn, error) {
	value := Credential{}
	if server != "" {
		value.Metadata = map[string]any{"server": server}
	}
	base, err := value.server()
	if err != nil {
		return DeviceSignIn{}, err
	}
	reply, err := postDevice(ctx, base+"/auth/device/code", map[string]any{
		"client_id": clientID, "supports_org_scope": true,
	})
	if err != nil {
		return DeviceSignIn{}, err
	}
	defer func() { _ = reply.Body.Close() }()
	if reply.StatusCode < 200 || reply.StatusCode >= 300 {
		return DeviceSignIn{}, statusError(reply)
	}
	var code struct {
		DeviceCode      string   `json:"device_code"`
		UserCode        string   `json:"user_code"`
		VerificationURI string   `json:"verification_uri_complete"`
		Interval        *float64 `json:"interval"`
	}
	if err := decodeJSON(reply, &code); err != nil {
		return DeviceSignIn{}, err
	}
	if code.DeviceCode == "" || code.UserCode == "" || code.VerificationURI == "" || code.Interval == nil ||
		*code.Interval < 0 || *code.Interval >= float64(math.MaxInt64)/float64(time.Second) {
		return DeviceSignIn{}, errors.New("invalid OpenCode Console device code response")
	}
	origin, err := url.Parse(base + "/")
	if err != nil {
		return DeviceSignIn{}, err
	}
	verification, err := origin.Parse(code.VerificationURI)
	if err != nil || (verification.Scheme != "http" && verification.Scheme != "https") {
		return DeviceSignIn{}, errors.New("invalid device verification URL")
	}
	return DeviceSignIn{URL: verification.String(), UserCode: code.UserCode, server: base, code: code.DeviceCode,
		interval: time.Duration(*code.Interval * float64(time.Second))}, nil
}

// Await polls Console until the device is approved, declined, or canceled.
func (device DeviceSignIn) Await(ctx context.Context) (Credential, error) {
	wait := device.interval
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return Credential{}, ctx.Err()
		case <-timer.C:
		}
		token, err := device.poll(ctx)
		if err != nil {
			return Credential{}, err
		}
		if token.Access != nil {
			return device.credential(ctx, token)
		}
		switch token.Error {
		case "authorization_pending":
		case "slow_down":
			wait += 5 * time.Second
		default:
			const denied = "Device authorization failed: %s"
			return Credential{}, fmt.Errorf(denied, token.Error) //nolint:staticcheck // Matches the stock attempt message.
		}
		timer.Reset(wait)
	}
}

func (device DeviceSignIn) poll(ctx context.Context) (deviceToken, error) {
	response, err := postDevice(ctx, device.server+"/auth/device/token", map[string]string{
		"grant_type": "urn:ietf:params:oauth:grant-type:device_code",
		"client_id":  clientID, "device_code": device.code,
	})
	if err != nil {
		return deviceToken{}, err
	}
	defer func() { _ = response.Body.Close() }()
	var token deviceToken
	err = decodeJSON(response, &token)
	return token, err
}

func (device DeviceSignIn) credential(ctx context.Context, token deviceToken) (Credential, error) {
	value := Credential{Type: "oauth", MethodID: DeviceMethod}
	if err := token.apply(&value); err != nil {
		return Credential{}, err
	}
	var user struct{ ID, Email *string }
	var orgs []struct{ ID, Name string }
	group, child := errgroup.WithContext(ctx)
	group.Go(func() error {
		return value.readConsoleJSON(child, device.server+"/api/user", &user)
	})
	group.Go(func() error {
		return value.readConsoleJSON(child, device.server+"/api/orgs", &orgs)
	})
	if err := group.Wait(); err != nil {
		return Credential{}, err
	}
	if user.ID == nil || user.Email == nil || orgs == nil {
		return Credential{}, errors.New("invalid OpenCode Console account response")
	}
	value.Metadata = map[string]any{"server": device.server, "accountID": *user.ID, "email": *user.Email}
	index := 0
	if token.OrgID != nil {
		index = slices.IndexFunc(orgs, func(org struct{ ID, Name string }) bool { return org.ID == *token.OrgID })
		if index < 0 {
			const missing = "OpenCode organization not found: %s"
			return Credential{}, fmt.Errorf(missing, *token.OrgID)
		}
	} else {
		order := collate.New(language.English)
		slices.SortFunc(orgs, func(a, b struct{ ID, Name string }) int {
			if byName := order.CompareString(a.Name, b.Name); byName != 0 {
				return byName
			}
			return order.CompareString(a.ID, b.ID)
		})
	}
	if index < len(orgs) {
		value.Metadata["orgID"], value.Metadata["orgName"] = orgs[index].ID, orgs[index].Name
	}
	return value, nil
}

func (c Credential) readConsoleJSON(ctx context.Context, endpoint string, output any) error {
	response, err := c.get(ctx, endpoint, "")
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return statusError(response)
	}
	return decodeJSON(response, output)
}
