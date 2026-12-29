package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Provider is a search integration advertised by the V2 API.
type Provider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Builtins lists the providers that ship independently of account sign-in.
var Builtins = [...]Provider{
	{"exa", "Exa"}, {"firecrawl", "Firecrawl"}, {"parallel", "Parallel"},
	{"tavily", "Tavily"}, {"tinyfish", "TinyFish"},
}

// Result is a normalized hit returned by the V2 API.
type Result struct {
	URL     string  `json:"url"`
	Title   *string `json:"title,omitempty"`
	Content *string `json:"content,omitempty"`
	Time    struct {
		Published *float64 `json:"published,omitempty"`
	} `json:"time"`
}

// ErrTool identifies a provider-reported MCP error, which can trigger failover.
var ErrTool = errors.New("websearch: MCP tool returned an error")

const (
	mcpAccept   = "application/json, text/event-stream"
	mcpLimit    = 256 << 10
	tinyfishURL = "https://agent.tinyfish.ai/mcp"
)

// Query performs a V2 search with a provider and its selected credential.
func (c *Client) Query(ctx context.Context, provider, query, key, agent string) ([]Result, error) {
	headers := map[string]string{"User-Agent": agent}
	args := map[string]any{"query": query}
	if key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	switch provider {
	case "exa":
		endpoint := c.ExaBase
		if key != "" {
			endpoint += "?exaApiKey=" + url.QueryEscape(key)
		}
		args["numResults"] = 8
		result, err := c.mcpQuery(ctx, endpoint, nil, "web_search_exa", args)
		return exaResults(result.firstText()), err
	case "firecrawl":
		args["limit"] = 8
		result, err := c.mcpQuery(ctx, "https://mcp.firecrawl.dev/v2/mcp", headers, "firecrawl_search", args)
		var response struct {
			Success *bool
			Data    struct{ Web []searchHit }
		}
		if err != nil || json.Unmarshal([]byte(result.firstText()), &response) != nil ||
			response.Success == nil || response.Data.Web == nil || !validHits(response.Data.Web, "") {
			return nil, err
		}
		return projectHits(response.Data.Web, "description"), nil
	case "parallel":
		args = map[string]any{"objective": query, "search_queries": []string{query}}
		result, err := c.mcpQuery(ctx, c.ParallelURL, headers, "web_search", args)
		if err != nil || result == nil {
			return nil, err
		}
		var response struct {
			SearchID  *string `json:"search_id"`
			SessionID *string `json:"session_id"`
			Results   []searchHit
		}
		err = json.Unmarshal(result.StructuredContent, &response)
		if err != nil || response.SearchID == nil || response.SessionID == nil ||
			response.Results == nil || !validHits(response.Results, "") {
			return nil, errors.New("invalid Parallel response")
		}
		for _, hit := range response.Results {
			if hit.Excerpts == nil {
				return nil, errors.New("invalid Parallel excerpts")
			}
		}
		return projectHits(response.Results, "excerpts"), nil
	case "tavily":
		if key == "" {
			headers["X-Tavily-Access-Mode"] = "keyless"
		}
		headers["X-Client-Name"] = "opencode2"
		args["search_depth"], args["chunks_per_source"], args["max_results"] = "basic", 3, 8
		body, _, err := c.post(ctx, "https://api.tavily.com/search", headers, "application/json", args, 4<<20)
		if err != nil {
			return nil, err
		}
		var response struct{ Results []searchHit }
		if json.Unmarshal(body, &response) != nil || response.Results == nil || !validHits(response.Results, "content") {
			return nil, errors.New("invalid Tavily response")
		}
		return projectHits(response.Results, "content"), nil
	case "tinyfish":
		headers = map[string]string{"User-Agent": agent, "X-TinyFish-Access-Mode": "keyless"}
		if key != "" {
			headers = map[string]string{"User-Agent": agent, "X-API-Key": key}
			if err := c.startTinyFish(ctx, headers); err != nil {
				return nil, err
			}
		}
		result, err := c.mcpQuery(ctx, tinyfishURL, headers, "search", args)
		var response struct{ Results []searchHit }
		if err != nil || json.Unmarshal([]byte(result.firstText()), &response) != nil ||
			response.Results == nil || !validHits(response.Results, "snippet") {
			return nil, err
		}
		return projectHits(response.Results, "snippet"), nil
	}
	return nil, fmt.Errorf("unknown web search provider %q", provider)
}

func (c *Client) startTinyFish(ctx context.Context, headers map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	initialize := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"clientInfo": map[string]string{"name": "opencode", "version": "1.0"}},
	}
	_, response, err := c.post(ctx, tinyfishURL, headers, mcpAccept, initialize, mcpLimit)
	if err != nil {
		return err
	}
	session := response.Get("Mcp-Session-Id")
	if session == "" {
		return errors.New("TinyFish initialize omitted the MCP session ID")
	}
	headers["Mcp-Session-Id"] = session
	_, _, err = c.post(ctx, tinyfishURL, headers, mcpAccept,
		map[string]string{"jsonrpc": "2.0", "method": "notifications/initialized"}, mcpLimit)
	return err
}

type structuredMCP struct {
	Content []struct {
		Type string
		Text *string
	}
	IsError           bool
	StructuredContent json.RawMessage
}

func (result *structuredMCP) firstText() string {
	if result != nil {
		for _, item := range result.Content {
			if item.Text != nil && *item.Text != "" {
				return *item.Text
			}
		}
	}
	return ""
}

func (c *Client) mcpQuery(ctx context.Context, endpoint string, headers map[string]string,
	tool string, args map[string]any,
) (*structuredMCP, error) {
	body, _, err := c.post(ctx, endpoint, headers, mcpAccept, mcpCall(tool, args), mcpLimit)
	if err != nil {
		return nil, err
	}
	for payload := range mcpPayloads(string(body)) {
		var message struct {
			ID, Error, Result json.RawMessage
			Method            *string
		}
		if json.Unmarshal([]byte(payload), &message) != nil || message.ID == nil || message.Method != nil {
			continue
		}
		if message.Error != nil {
			return nil, errors.New("websearch: MCP request failed")
		}
		if message.Result == nil {
			continue
		}
		var result structuredMCP
		if err := json.Unmarshal(message.Result, &result); err != nil {
			return nil, err
		}
		if result.IsError {
			return nil, ErrTool
		}
		if result.Content == nil {
			return nil, errors.New("websearch: MCP result omitted content")
		}
		for _, item := range result.Content {
			if item.Type != "text" || item.Text == nil {
				return nil, errors.New("websearch: invalid MCP result content")
			}
		}
		return &result, nil
	}
	return nil, nil
}

type searchHit struct {
	URL, Title, Content, Description, Snippet *string
	Published                                 string `json:"publish_date"`
	Excerpts                                  []string
}

func validHits(hits []searchHit, required string) bool {
	for _, hit := range hits {
		if hit.URL == nil || (required != "" && hit.Title == nil) ||
			(required == "content" && hit.Content == nil) || (required == "snippet" && hit.Snippet == nil) {
			return false
		}
	}
	return true
}

func projectHits(hits []searchHit, contentField string) []Result {
	results := make([]Result, 0, len(hits))
	for _, hit := range hits {
		result := Result{URL: *hit.URL, Title: hit.Title}
		if result.Title != nil && *result.Title == "" && (contentField == "description" || contentField == "excerpts") {
			result.Title = nil
		}
		switch contentField {
		case "content":
			result.Content = nonempty(hit.Content)
		case "description":
			result.Content = nonempty(hit.Description)
		case "snippet":
			result.Content = nonempty(hit.Snippet)
		case "excerpts":
			if len(hit.Excerpts) > 0 {
				content := strings.Join(hit.Excerpts, "\n\n")
				result.Content = &content
			}
			result.Time.Published = publicationMillis(hit.Published)
		}
		results = append(results, result)
	}
	return results
}

var (
	exaURL       = regexp.MustCompile(`(?m)^URL:\s*(.+)$`)
	exaTitle     = regexp.MustCompile(`(?m)^Title:\s*(.+)$`)
	exaPublished = regexp.MustCompile(`(?m)^Published:\s*(.+)$`)
	exaContent   = regexp.MustCompile(`(?m)^(?:Highlights|Text):\s*([\s\S]*)$`)
)

func exaResults(text string) []Result {
	find := func(pattern *regexp.Regexp, block string) string {
		if match := pattern.FindStringSubmatch(block); len(match) != 0 {
			return strings.TrimSpace(match[1])
		}
		return ""
	}
	var results []Result
	for _, block := range strings.Split(text, "\n\n---\n\n") {
		address := find(exaURL, block)
		if address == "" {
			continue
		}
		title, content := find(exaTitle, block), find(exaContent, block)
		result := Result{URL: address, Content: nonempty(&content)}
		if title != "N/A" {
			result.Title = nonempty(&title)
		}
		result.Time.Published = publicationMillis(find(exaPublished, block))
		results = append(results, result)
	}
	return results
}

func nonempty(value *string) *string {
	if value != nil && *value != "" {
		return value
	}
	return nil
}

func publicationMillis(value string) *float64 {
	for _, layout := range []string{time.RFC3339Nano, time.DateOnly, time.RFC1123, time.RFC1123Z, time.DateTime, "2006-01-02T15:04:05"} {
		if date, err := time.Parse(layout, value); err == nil {
			millis := float64(date.UnixMilli())
			return &millis
		}
	}
	return nil
}

// DecodeResults validates results produced by a plugin or the Console.
func DecodeResults(raw json.RawMessage) ([]Result, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errors.New("websearch: missing results array")
	}
	results := make([]Result, len(rows))
	for i, row := range rows {
		var required struct {
			URL  *string
			Time *map[string]json.RawMessage
		}
		if json.Unmarshal(row, &required) != nil || required.URL == nil || required.Time == nil {
			return nil, errors.New("websearch: invalid result")
		}
		if err := json.Unmarshal(row, &results[i]); err != nil {
			return nil, err
		}
	}
	return results, nil
}
