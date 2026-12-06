package v2

import (
	"context"
	"net/http"
)

// CatalogModel describes a native model and the variants available in a workspace.
type CatalogModel struct {
	Model
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	Variants []struct {
		ID string `json:"id"`
	} `json:"variants"`
	Limit struct {
		Context int64 `json:"context"`
	} `json:"limit"`
}

// CatalogAgent is an agent published for a native workspace.
type CatalogAgent struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Mode        string `json:"mode"`
	Hidden      bool   `json:"hidden"`
}

// Models returns the model catalog at the specified location.
func (c *Client) Models(ctx context.Context, directory string) ([]CatalogModel, error) {
	var response envelope[[]CatalogModel]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "model")
	return response.Data, err
}

// DefaultModel returns the workspace default, when it has a configured provider.
func (c *Client) DefaultModel(ctx context.Context, directory string) (*CatalogModel, error) {
	var response envelope[*CatalogModel]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "model", "default")
	return response.Data, err
}

// Agents returns the agents at the specified native location.
func (c *Client) Agents(ctx context.Context, directory string) ([]CatalogAgent, error) {
	var response envelope[[]CatalogAgent]
	err := c.json(ctx, http.MethodGet, locationQuery(directory), nil, &response, "api", "agent")
	return response.Data, err
}
