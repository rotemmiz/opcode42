package mcp

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// CatalogResource retains the server that advertised a resource.
type CatalogResource struct {
	Server   string
	Resource mcp.Resource
}

// CatalogTemplate retains the server that advertised a resource template.
type CatalogTemplate struct {
	Server   string
	Template mcp.ResourceTemplate
}

type resourceTemplateConn interface {
	GetServerCapabilities() mcp.ServerCapabilities
	ListResourceTemplates(context.Context, mcp.ListResourceTemplatesRequest) (*mcp.ListResourceTemplatesResult, error)
}

type resourceTemplateLoad struct {
	done      chan struct{}
	templates []mcp.ResourceTemplate
}

// ResourceCatalog lists resources and templates with their origin servers.
// Multiple servers may expose the same URI. Unavailable lists are omitted.
func (m *Manager) ResourceCatalog(ctx context.Context) ([]CatalogResource, []CatalogTemplate) {
	if ctx.Err() != nil {
		return nil, nil
	}
	m.connect(ctx)
	m.mu.Lock()
	clients := maps.Clone(m.clients)
	names := slices.Sorted(maps.Keys(clients))
	var resources []CatalogResource
	for _, name := range names {
		for _, resource := range m.resources[name] {
			if resource.URI != "" && resource.Name != "" {
				resources = append(resources, CatalogResource{Server: name, Resource: resource})
			}
		}
	}
	m.mu.Unlock()

	var templates []CatalogTemplate
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		for _, template := range m.resourceTemplates(ctx, name, clients[name]) {
			if template.URITemplate != nil && template.Name != "" {
				templates = append(templates, CatalogTemplate{Server: name, Template: template})
			}
		}
	}
	return resources, templates
}

func (m *Manager) resourceTemplates(ctx context.Context, name string, connection conn) []mcp.ResourceTemplate {
	m.mu.Lock()
	if m.clients[name] != connection {
		m.mu.Unlock()
		return nil
	}
	if cached := m.templates[name]; cached != nil {
		m.mu.Unlock()
		select {
		case <-cached.done:
			return cached.templates
		case <-ctx.Done():
			return nil
		}
	}
	client, ok := connection.(resourceTemplateConn)
	if !ok || client.GetServerCapabilities().Resources == nil {
		m.mu.Unlock()
		return nil
	}
	load := &resourceTemplateLoad{done: make(chan struct{})}
	if m.templates == nil {
		m.templates = map[string]*resourceTemplateLoad{}
	}
	m.templates[name] = load
	timeout := defaultTimeout
	if cfg, ok := m.serverConfig(name); ok {
		if cfg.Timeout > 0 {
			timeout = time.Duration(cfg.Timeout) * time.Millisecond
		}
		timeout = cfg.catalogTimeout(timeout)
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := client.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
	m.mu.Lock()
	defer m.mu.Unlock()
	defer close(load.done)
	if m.templates[name] != load {
		return nil
	}
	if err != nil || result == nil {
		delete(m.templates, name)
		return nil
	}
	load.templates = result.ResourceTemplates
	return load.templates
}
