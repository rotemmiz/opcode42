package opencodeconsole

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/rotemmiz/opcode42/internal/websearch"
)

// Search executes one query with the selected workspace credential.
func (c Credential) Search(ctx context.Context, query string) ([]websearch.Result, error) {
	server, err := c.server()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	input, err := json.Marshal(map[string]string{"query": query, "providerID": "opencode"})
	if err != nil {
		return nil, err
	}
	req, err := request(ctx, http.MethodPost, server+"/api/websearch", bytes.NewReader(input))
	if err != nil {
		return nil, err
	}
	c.authorize(req, "X-Org-Id")
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode/100 != 2 {
		return nil, &websearch.HTTPError{Status: response.StatusCode, RetryAfter: response.Header.Get("Retry-After")}
	}
	var result struct {
		ProviderID string
		Results    json.RawMessage
	}
	if err := decodeJSON(response, &result); err != nil {
		return nil, err
	}
	if result.ProviderID != "opencode" {
		return nil, errors.New("OpenCode Console returned the wrong search provider")
	}
	return websearch.DecodeResults(result.Results)
}
