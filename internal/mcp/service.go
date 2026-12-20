package mcp

import (
	"context"
	"errors"
	"reflect"

	"github.com/mark3labs/mcp-go/mcp"
)

// ErrServerNotFound is returned by the mutating operations when a name resolves
// to no configured (or runtime-added) MCP server. The HTTP layer maps it to
// opencode's McpServerNotFoundError (HTTP 404; handlers/mcp.ts).
var ErrServerNotFound = errors.New("MCP server not found")

// ErrOAuthDisabled is returned by StartAuth/Authenticate when the named server is
// not a remote server or has OAuth opted out (`oauth: false`). The HTTP layer
// maps it to opencode's McpUnsupportedOAuthError (HTTP 400).
var ErrOAuthDisabled = errors.New("MCP server does not support OAuth")

// Activate starts a configured entry with its default enabled state.
func (m *Manager) Activate(ctx context.Context, name string) {
	m.mu.Lock()
	server := m.servers[name]
	m.mu.Unlock()
	m.connectOne(ctx, name, server)
}

// serverConfig returns the configuration for name, preferring a runtime-added
// (dynamic) entry over the config-loaded one. ok=false ⇒ ErrServerNotFound.
// Caller holds m.mu.
func (m *Manager) serverConfig(name string) (Server, bool) {
	if s, ok := m.dynamic[name]; ok {
		return s, true
	}
	s, ok := m.servers[name]
	return s, ok
}

// Add registers a new MCP server at runtime and connects it, returning the full
// status map (mcp/index.ts add → { status }). It overrides any prior entry of the
// same name.
func (m *Manager) Add(ctx context.Context, name string, s Server) map[string]Status {
	m.connect(ctx)
	s.Name = name
	m.mu.Lock()
	if m.dynamic == nil {
		m.dynamic = map[string]Server{}
	}
	previous, exists := m.serverConfig(name)
	m.dynamic[name] = s
	m.mu.Unlock()

	if !s.NativeV2 || !exists || !reflect.DeepEqual(previous, s) {
		m.connectOne(ctx, name, s)
	}
	return m.Status(ctx)
}

// Connect force-enables and (re)connects an existing server (mcp/index.ts
// connect: createAndStore with enabled:true). Returns ErrServerNotFound for an
// unknown name.
func (m *Manager) Connect(ctx context.Context, name string) error {
	m.connect(ctx)
	m.mu.Lock()
	s, ok := m.serverConfig(name)
	m.mu.Unlock()
	if !ok {
		return ErrServerNotFound
	}
	enabled := true
	s.Enabled = &enabled
	m.connectOne(ctx, name, s)
	return nil
}

// Disconnect closes an existing server's connection and marks it disabled
// (mcp/index.ts disconnect). Returns ErrServerNotFound for an unknown name.
func (m *Manager) Disconnect(ctx context.Context, name string) error {
	m.connect(ctx)
	m.mu.Lock()
	s, ok := m.serverConfig(name)
	if !ok {
		m.mu.Unlock()
		return ErrServerNotFound
	}
	client := m.detachLocked(name)
	m.forgetSkillListing(name)
	m.status[name] = Status{Status: "disabled"}
	m.mu.Unlock()
	closeConnection(client)
	m.publishStatus(s, client != nil)
	return nil
}

// Remove drops an entry and its connection from this manager's runtime.
func (m *Manager) Remove(ctx context.Context, name string) error {
	m.connect(ctx)
	m.mu.Lock()
	s, ok := m.serverConfig(name)
	if !ok {
		m.mu.Unlock()
		return ErrServerNotFound
	}
	client := m.detachLocked(name)
	m.forgetSkillListing(name)
	delete(m.servers, name)
	delete(m.dynamic, name)
	delete(m.status, name)
	m.mu.Unlock()
	closeConnection(client)
	m.publishStatus(s, client != nil)
	return nil
}

// SupportsOAuth reports whether name is a remote server with OAuth not disabled
// (mcp/index.ts supportsOAuth). Returns ErrServerNotFound for an unknown name.
func (m *Manager) SupportsOAuth(ctx context.Context, name string) (bool, error) {
	m.connect(ctx)
	m.mu.Lock()
	s, ok := m.serverConfig(name)
	m.mu.Unlock()
	if !ok {
		return false, ErrServerNotFound
	}
	return s.Type == "remote" && !s.oauthDisabled(), nil
}

// HasStoredTokens reports whether name has persisted OAuth tokens
// (mcp/index.ts hasStoredTokens).
func (m *Manager) HasStoredTokens(name string) bool { return hasStoredTokens(name) }

// Exists reports whether name resolves to a configured/added server. Used by the
// HTTP layer to 404 auth-remove on an unknown name (handlers/mcp.ts authRemove).
func (m *Manager) Exists(ctx context.Context, name string) bool {
	m.connect(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.serverConfig(name)
	return ok
}

// StartAuth begins an OAuth flow for a remote server: it performs dynamic client
// registration if needed, generates PKCE + state, and returns the browser
// authorization URL and the oauthState (mcp/index.ts startAuth → { authorizationUrl,
// oauthState }). The pending flow is stashed so FinishAuth can complete it.
func (m *Manager) StartAuth(ctx context.Context, name string) (authURL, oauthState string, err error) {
	m.connect(ctx)
	m.mu.Lock()
	s, ok := m.serverConfig(name)
	m.mu.Unlock()
	if !ok {
		return "", "", ErrServerNotFound
	}
	if s.Type != "remote" || s.oauthDisabled() {
		return "", "", ErrOAuthDisabled
	}

	url, fl, err := startAuthFlow(ctx, name, s)
	if err != nil {
		return "", "", err
	}
	m.mu.Lock()
	if m.pending == nil {
		m.pending = map[string]*authFlow{}
	}
	m.pending[name] = fl
	m.mu.Unlock()
	return url, fl.state, nil
}

// FinishAuth completes a pending OAuth flow with the authorization code: it
// exchanges the code for tokens, then reconnects the server and returns its new
// status (mcp/index.ts finishAuth → Status). Returns ErrServerNotFound for an
// unknown name.
func (m *Manager) FinishAuth(ctx context.Context, name, code string) (Status, error) {
	m.connect(ctx)
	m.mu.Lock()
	s, ok := m.serverConfig(name)
	fl := m.pending[name]
	m.mu.Unlock()
	if !ok {
		return Status{}, ErrServerNotFound
	}
	if fl == nil {
		return Status{Status: "failed", Error: "no pending OAuth flow for MCP server: " + name}, nil
	}

	if err := finishAuthFlow(ctx, name, fl, code); err != nil {
		return Status{Status: "failed", Error: "OAuth completion failed: " + err.Error()}, nil
	}
	m.mu.Lock()
	delete(m.pending, name)
	m.mu.Unlock()

	// Reconnect now that tokens are stored; the persistent token store
	// authenticates the new connection transparently.
	enabled := true
	s.Enabled = &enabled
	m.connectOne(ctx, name, s)
	return m.statusOf(name), nil
}

// RemoveAuth deletes a server's stored OAuth credentials and cancels any pending
// flow (mcp/index.ts removeAuth). It does not disconnect an already-connected
// client.
func (m *Manager) RemoveAuth(name string) error {
	m.mu.Lock()
	delete(m.pending, name)
	m.mu.Unlock()
	return removeAuthEntry(name)
}

// statusOf returns the cached status for name (disabled if unknown). Used after a
// reconnect to report the resulting status.
func (m *Manager) statusOf(name string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.status[name]; ok {
		return st
	}
	return Status{Status: "disabled"}
}

// connectOne (re)connects a single server and publishes its status/client/tools
// into the live maps, replacing any prior connection. A disabled server is closed
// and marked disabled; a dial failure is classified (failed/needs_auth/…) like
// the initial connect. It dials WITHOUT holding m.mu (I/O), then publishes under
// the lock, dropping the result if Close ran during the dial.
func (m *Manager) connectOne(ctx context.Context, name string, s Server) {
	key := m.prepareSkillListing(ctx, s)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	var previous conn
	enabled := s.enabled()
	if s.NativeV2 || !enabled {
		previous = m.detachLocked(name)
		m.ensureMaps()
		status := "disabled"
		if enabled {
			status = "pending"
		}
		m.status[name] = Status{Status: status}
	}
	m.mu.Unlock()
	closeConnection(previous)
	m.publishStatus(s, previous != nil)
	if !enabled || (s.NativeV2 && ctx.Err() != nil) {
		return
	}

	client, tools, resources, title, err := m.dialAndList(ctx, name, s)
	status := Status{Status: "connected", Title: title}
	if err != nil {
		status = m.dialErrorStatus(ctx, name, s, err)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		closeConnection(client)
		return
	}
	previous = m.detachLocked(name)
	m.ensureMaps()
	if client != nil {
		m.clients[name] = client
		m.tools[name] = tools
		m.resources[name] = resources
		m.attachSkillConnection(ctx, s, key, client)
	}
	m.status[name] = status
	m.noteSkillConnectionStatus(name, status)
	m.mu.Unlock()
	closeConnection(previous)
	m.publishStatus(s, client != nil)
	if client != nil {
		m.scheduleSkillList(name, client)
	}
}

func (m *Manager) publishStatus(s Server, resourcesChanged bool) {
	if !s.NativeV2 || m.bus == nil {
		return
	}
	data := map[string]string{"server": s.Name}
	if resourcesChanged {
		m.bus.Publish("mcp.resources.changed", data)
	}
	m.bus.Publish("mcp.status.changed", data)
}

// ensureMaps lazily initializes the live maps (the initial connect may have early
// -returned on a closed manager). Caller holds m.mu.
func (m *Manager) ensureMaps() {
	if m.status == nil {
		m.status = map[string]Status{}
	}
	if m.clients == nil {
		m.clients = map[string]conn{}
	}
	if m.tools == nil {
		m.tools = map[string][]mcp.Tool{}
	}
	if m.resources == nil {
		m.resources = map[string][]mcp.Resource{}
	}
}

// detachLocked forgets the cached connection. The caller closes it after
// releasing m.mu so teardown never blocks unrelated catalog reads.
func (m *Manager) detachLocked(name string) conn {
	client := m.clients[name]
	delete(m.clients, name)
	delete(m.tools, name)
	delete(m.resources, name)
	delete(m.templates, name)
	if skills := m.skills[name]; skills != nil {
		skills.cancel()
	}
	return client
}

func closeConnection(client conn) {
	if client != nil {
		_ = client.Close()
	}
}
