package v2

import (
	"context"
	"net/http"
)

// MCPServer is a configured MCP integration and its workspace status.
type MCPServer struct {
	Name          string    `json:"name"`
	Title         string    `json:"title,omitempty"`
	IntegrationID string    `json:"integrationID,omitempty"`
	Status        MCPStatus `json:"status"`
}

// MCPStatus is the native server status and optional failure reason.
type MCPStatus struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// MCPServers lists MCP servers for the specified location.
func (c *Client) MCPServers(ctx context.Context, directory string) ([]MCPServer, error) {
	var response envelope[[]MCPServer]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "mcp")
	return response.Data, err
}

// MCPResource identifies a concrete resource and the server that owns it.
// URI is an opaque MCP reference.
type MCPResource struct {
	Server      string `json:"server"`
	Name        string `json:"name"`
	URI         string `json:"uri"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// MCPResourceTemplate describes a parameterized resource reference.
type MCPResourceTemplate struct {
	Server      string `json:"server"`
	Name        string `json:"name"`
	URITemplate string `json:"uriTemplate"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// MCPResourceCatalog keeps concrete resources and templates distinct.
type MCPResourceCatalog struct {
	Resources []MCPResource         `json:"resources"`
	Templates []MCPResourceTemplate `json:"templates"`
}

// MCPResources lists resources and templates for the specified location.
func (c *Client) MCPResources(ctx context.Context, directory string) (MCPResourceCatalog, error) {
	var response envelope[MCPResourceCatalog]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "mcp", "resource")
	return response.Data, err
}

// Skill is a skill available in one workspace. Content can be empty when
// OpenCode loads the skill body on demand. Path may be a server-local path or
// a virtual skill URI.
type Skill struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Path        string `json:"path"`
	Content     string `json:"content"`
	AutoInvoke  *bool  `json:"autoinvoke,omitempty"`
}

// Skills lists available skills for the specified location.
func (c *Client) Skills(ctx context.Context, directory string) ([]Skill, error) {
	var response envelope[[]Skill]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "skill")
	return response.Data, err
}
