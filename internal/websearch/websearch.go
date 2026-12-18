// Package websearch implements the websearch tool's provider, mirroring
// opencode (tool/websearch.ts + mcp-websearch.ts): it calls Exa's or Parallel's
// hosted MCP endpoint (JSON-RPC tools/call) and returns the result text. It is
// flag-gated by env — with no EXA_API_KEY/PARALLEL_API_KEY it returns a clear
// "not configured" error rather than failing the run.
package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/httptransport"
)

// Hosted MCP endpoints (mcp-websearch.ts:4-7).
const (
	exaBase     = "https://mcp.exa.ai/mcp"
	parallelURL = "https://search.parallel.ai/mcp"
)

// Client is an env-configured web-search provider. The base URLs are fields so
// tests can point them at a stub server.
type Client struct {
	HTTP        *http.Client
	ExaBase     string
	ParallelURL string
}

// New builds a Client with the default hosted endpoints.
func New() *Client {
	return &Client{
		HTTP: &http.Client{
			Transport: httptransport.WithSystemTrust(), Timeout: 25 * time.Second,
			CheckRedirect: func(request *http.Request, previous []*http.Request) error {
				if len(previous) >= 10 ||
					(request.Header.Get("X-API-Key") != "" &&
						(request.URL.Scheme != previous[0].URL.Scheme || request.URL.Host != previous[0].URL.Host)) {
					return http.ErrUseLastResponse
				}
				return nil
			},
		},
		ExaBase:     exaBase,
		ParallelURL: parallelURL,
	}
}

// Search runs a query against the configured provider and returns the result
// text. Provider selection mirrors opencode: OPENCODE_WEBSEARCH_PROVIDER wins,
// else whichever API key is present (websearch.ts:35-42).
func (c *Client) Search(ctx context.Context, query string) (string, error) {
	provider, endpoint, headers, err := c.resolve()
	if err != nil {
		return "", err
	}
	var name string
	var args map[string]any
	if provider == "parallel" {
		name = "web_search"
		args = map[string]any{"objective": query, "search_queries": []string{query}}
	} else {
		name = "web_search_exa"
		args = map[string]any{"query": query, "type": "auto", "numResults": 8, "livecrawl": "fallback"}
	}
	text, err := c.callMCP(ctx, endpoint, headers, name, args)
	if err != nil {
		return "", err
	}
	if text == "" {
		return "No search results found. Please try a different query.", nil
	}
	return text, nil
}

// resolve picks the provider + endpoint + headers from env, or errors when no
// provider is configured.
func (c *Client) resolve() (provider, endpoint string, headers map[string]string, err error) {
	exaKey := os.Getenv("EXA_API_KEY")
	parallelKey := os.Getenv("PARALLEL_API_KEY")
	switch os.Getenv("OPENCODE_WEBSEARCH_PROVIDER") {
	case "parallel":
		provider = "parallel"
	case "exa":
		provider = "exa"
	default:
		switch {
		case parallelKey != "":
			provider = "parallel"
		case exaKey != "":
			provider = "exa"
		default:
			return "", "", nil, fmt.Errorf("websearch: no provider configured (set EXA_API_KEY or PARALLEL_API_KEY)")
		}
	}
	if provider == "parallel" {
		if parallelKey == "" {
			return "", "", nil, fmt.Errorf("websearch: PARALLEL_API_KEY is required for the parallel provider")
		}
		return provider, c.ParallelURL, map[string]string{"Authorization": "Bearer " + parallelKey}, nil
	}
	if exaKey == "" {
		return "", "", nil, fmt.Errorf("websearch: EXA_API_KEY is required for the exa provider")
	}
	return provider, c.ExaBase + "?exaApiKey=" + url.QueryEscape(exaKey), nil, nil
}

// mcpResult is the JSON-RPC tools/call result envelope (mcp-websearch.ts:9-17).
type mcpResult struct {
	Result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
}

// callMCP POSTs a JSON-RPC tools/call and returns the first content text. The
// response is either a direct JSON object or an SSE stream of data: lines.
func (c *Client) callMCP(ctx context.Context, endpoint string, headers map[string]string, tool string, args map[string]any) (string, error) {
	body, _, err := c.post(ctx, endpoint, headers, "application/json, text/event-stream", mcpCall(tool, args), 4<<20)
	if err != nil {
		return "", err
	}
	return parseResponse(string(body)), nil
}

func mcpCall(tool string, args map[string]any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	}
}

// HTTPError retains the status and retry information from a failed search.
type HTTPError struct {
	Status     int
	RetryAfter string
}

func (err *HTTPError) Error() string {
	return fmt.Sprintf("websearch: provider returned HTTP %d", err.Status)
}

func (c *Client) post(ctx context.Context, endpoint string, headers map[string]string, accept string,
	input any, limit int64,
) ([]byte, http.Header, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, nil, &HTTPError{resp.StatusCode, resp.Header.Get("Retry-After")}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(body)) > limit {
		return nil, nil, fmt.Errorf("websearch: provider response exceeded %d bytes", limit)
	}
	return body, resp.Header, err
}

// parseResponse extracts the result text from a direct JSON body or an SSE
// stream (mcp-websearch.ts:29-43).
func parseResponse(body string) string {
	for payload := range mcpPayloads(body) {
		if text := parsePayload(payload); text != "" {
			return text
		}
	}
	return ""
}

func mcpPayloads(body string) iter.Seq[string] {
	return func(yield func(string) bool) {
		if !yield(strings.TrimSpace(body)) {
			return
		}
		for line := range strings.SplitSeq(body, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok && !yield(strings.TrimSpace(data)) {
				return
			}
		}
	}
}

func parsePayload(s string) string {
	if !strings.HasPrefix(s, "{") {
		return ""
	}
	var r mcpResult
	if json.Unmarshal([]byte(s), &r) != nil {
		return ""
	}
	for _, item := range r.Result.Content {
		if item.Text != "" {
			return item.Text
		}
	}
	return ""
}
