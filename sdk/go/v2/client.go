// Package v2 provides the native OpenCode V2 client contract used by Opcode TUI.
package v2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const maxJSONResponse = 16 << 20

// Native prompts, history, and events carry base64 for files of up to 20 MB.
const maxAttachmentResponse = 64 << 20

// ErrProtocol indicates that the endpoint did not return the requested V2 wire format.
var ErrProtocol = errors.New("server did not return an OpenCode V2 response")

// ErrResponseTooLarge indicates that the response exceeded the request's JSON budget.
var ErrResponseTooLarge = errors.New("OpenCode V2 response exceeded the size limit")

var routeID = regexp.MustCompile(`^[[:alnum:]_.~-]+$`)

// HTTPError reports an unsuccessful native V2 response.
type HTTPError struct {
	StatusCode int
	Kind       string
	Message    string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("OpenCode V2 HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("OpenCode V2 HTTP %d", e.StatusCode)
}

// Options configures authentication and optional transport overrides.
type Options struct {
	Password   string
	HTTPClient *http.Client
}

// Client binds all requests and streams to one endpoint and its credentials.
type Client struct {
	base     *url.URL
	password string
	rest     http.Client
	stream   http.Client
}

// New constructs a V2 client without contacting the server. Use Info to verify it.
func New(serverURL string, options Options) (*Client, error) {
	base, err := url.Parse(serverURL)
	if err != nil {
		return nil, errors.New("invalid server URL")
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" ||
		base.User != nil || base.Fragment != "" || base.RawQuery != "" || base.ForceQuery {
		return nil, errors.New("enter an HTTP or HTTPS server URL without credentials, query or fragment")
	}

	rest := http.Client{Timeout: 30 * time.Second}
	if options.HTTPClient != nil {
		rest = *options.HTTPClient
	}
	rest.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	stream := rest
	stream.Timeout = 0
	return &Client{base: base, password: options.Password, rest: rest, stream: stream}, nil
}

func (c *Client) request(
	ctx context.Context,
	method string,
	query url.Values,
	body io.Reader,
	segments ...string,
) (*http.Request, error) {
	endpoint := *c.base
	path := strings.TrimRight(endpoint.EscapedPath(), "/")
	for _, segment := range segments {
		path += "/" + url.PathEscape(segment)
	}
	var err error
	endpoint.Path, err = url.PathUnescape(path)
	if err != nil {
		return nil, err
	}
	endpoint.RawPath = path
	endpoint.RawQuery = query.Encode()

	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return nil, err
	}
	if c.password != "" {
		request.SetBasicAuth("opencode", c.password)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

func (c *Client) json(ctx context.Context, method string, query url.Values, body, result any, segments ...string) error {
	return c.requestJSON(ctx, method, query, body, result, http.StatusOK, segments...)
}

func (c *Client) noContent(ctx context.Context, method string, body any, segments ...string) error {
	return c.requestJSON(ctx, method, nil, body, nil, http.StatusNoContent, segments...)
}

func (c *Client) requestJSON(
	ctx context.Context, method string, query url.Values, body, result any, status int, segments ...string,
) error {
	return c.requestJSONLimited(ctx, method, query, body, result, status, maxJSONResponse, segments...)
}

func (c *Client) requestJSONLimited(
	ctx context.Context, method string, query url.Values, body, result any, status int, limit int64, segments ...string,
) error {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := c.request(ctx, method, query, payload, segments...)
	if err != nil {
		return err
	}
	return c.sendJSONLimited(request, result, status, limit)
}

func (c *Client) sendJSON(request *http.Request, result any, status int) error {
	return c.sendJSONLimited(request, result, status, maxJSONResponse)
}

func (c *Client) sendJSONLimited(request *http.Request, result any, status int, limit int64) error {
	request.Header.Set("Accept", "application/json")
	response, err := c.rest.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != status {
		return readHTTPError(response)
	}
	if status == http.StatusNoContent {
		return nil
	}
	if !matchesMediaType(response, "application/json") {
		return ErrProtocol
	}
	if response.ContentLength > limit {
		return ErrResponseTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > limit {
		return ErrResponseTooLarge
	}
	if err := json.Unmarshal(raw, result); err != nil {
		return fmt.Errorf("%w: %s", ErrProtocol, err)
	}
	return nil
}

func matchesMediaType(response *http.Response, expected string) bool {
	actual, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	return err == nil && actual == expected
}

func readHTTPError(response *http.Response) error {
	failure := &HTTPError{StatusCode: response.StatusCode}
	if matchesMediaType(response, "application/json") {
		var body struct {
			Kind    string `json:"_tag"`
			Message string `json:"message"`
		}
		if json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&body) == nil {
			failure.Kind, failure.Message = body.Kind, body.Message
		}
	}
	return failure
}

func validateID(id string) error {
	if id == "." || id == ".." || !routeID.MatchString(id) {
		return errors.New("invalid OpenCode ID")
	}
	return nil
}
