// Package opencodeconsole reads the Console services for a saved credential.
package opencodeconsole

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Credential carries the Console token and workspace selected during sign-in.
type Credential struct {
	Type     string         `json:"type"`
	MethodID string         `json:"methodID,omitempty"`
	Key      string         `json:"key,omitempty"`
	Access   string         `json:"access,omitempty"`
	Refresh  string         `json:"refresh,omitempty"`
	Expires  int64          `json:"expires"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

func (c Credential) server() (string, error) {
	const defaultServer = "https://opencode.ai/console"
	const retiredServer = "https://console.opencode.ai"
	server, ok := c.Metadata["server"].(string)
	if !ok {
		server = defaultServer
	}
	if server == retiredServer || strings.HasPrefix(server, retiredServer+"/") {
		server = defaultServer + strings.TrimPrefix(server, retiredServer)
	}
	base, err := url.Parse(server)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") ||
		base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return "", errors.New("invalid OpenCode Console server URL")
	}
	return strings.TrimRight(server, "/"), nil
}

func (c Credential) token() string {
	if c.Type == "oauth" {
		return c.Access
	}
	return c.Key
}

var client = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(request *http.Request, previous []*http.Request) error {
		if len(previous) >= 10 || request.URL.Scheme != previous[0].URL.Scheme ||
			!strings.EqualFold(request.URL.Host, previous[0].URL.Host) {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

func postDevice(ctx context.Context, endpoint string, values any) (*http.Response, error) {
	body, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	req, err := request(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func (c Credential) get(ctx context.Context, endpoint, orgHeader string) (*http.Response, error) {
	req, err := request(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req, orgHeader)
	return client.Do(req)
}

func (c Credential) authorize(req *http.Request, orgHeader string) {
	req.Header.Set("Authorization", "Bearer "+c.token())
	if org, ok := c.Metadata["orgID"].(string); orgHeader != "" && ok {
		req.Header.Set(orgHeader, org)
	}
}

func request(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func statusError(response *http.Response) error {
	return fmt.Errorf("StatusCode: non 2xx status code (%d %s %s)",
		response.StatusCode, response.Request.Method, response.Request.URL)
}

func decodeJSON(response *http.Response, output any) error {
	const maxResponse = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(raw) > maxResponse {
		return errors.New("OpenCode Console response is too large")
	}
	return json.Unmarshal(raw, output)
}

// Capabilities contains services enabled for the selected Console workspace.
type Capabilities struct {
	Artifacts     bool
	WebSearch     bool
	VoiceProvider json.RawMessage
}

// Capabilities reads the remote config shared by Console services.
func (c Credential) Capabilities(ctx context.Context) (Capabilities, error) {
	server, err := c.server()
	if err != nil {
		return Capabilities{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	response, err := c.get(ctx, server+"/api/v2/config", "X-Org-Id")
	if err != nil {
		return Capabilities{}, err
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusForbidden, http.StatusNotFound, http.StatusUnauthorized:
		return Capabilities{}, nil
	}
	if response.StatusCode/100 != 2 {
		return Capabilities{}, statusError(response)
	}
	var document map[string]json.RawMessage
	if err := decodeJSON(response, &document); err != nil {
		return Capabilities{}, err
	}
	var search struct{ Provider string }
	var providers map[string]json.RawMessage
	_ = json.Unmarshal(document["providers"], &providers)
	return Capabilities{
		Artifacts:     document != nil && len(response.Header.Values("X-Opencode-Artifacts")) > 0,
		WebSearch:     json.Unmarshal(document["websearch"], &search) == nil && search.Provider == "opencode",
		VoiceProvider: providers["opencode"],
	}, nil
}
