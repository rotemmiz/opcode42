package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
)

// ErrSkillOffline means the skill is listed but its connection cannot read files.
var ErrSkillOffline = errors.New("MCP skill connection is unavailable")

type skillRetry struct {
	retryAt  time.Time
	failures int
	reason   string
}

func (m *Manager) noteSkillConnectionStatus(name string, status Status) {
	current := m.skills[name]
	if current == nil {
		return
	}
	if status.Status != "failed" {
		current.retry.Store(nil)
		return
	}
	failures := 1
	if previous := current.retry.Load(); previous != nil {
		failures += previous.failures
	}
	delay := min(10*time.Second, time.Second<<min(failures-1, 4))
	current.retry.Store(&skillRetry{retryAt: time.Now().Add(delay), failures: failures, reason: status.Error})
}

type skillOfflineError struct {
	message         string
	transportFailed bool
}

func (err skillOfflineError) Error() string { return err.message }
func (err skillOfflineError) Unwrap() error { return ErrSkillOffline }

func skillTransportError(err error) error {
	if errors.Is(err, transport.ErrTransportClosed) || errors.Is(err, transport.ErrSessionTerminated) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) {
		return skillOfflineError{message: err.Error(), transportFailed: true}
	}
	return err
}

func (connection *skillConnection) offlineError() error {
	message := fmt.Sprintf("MCP server %q does not offer skills", connection.server)
	if retry := connection.retry.Load(); retry != nil {
		message = fmt.Sprintf("MCP server %q lost its connection: %s. It reconnects on the next call; try again shortly.",
			connection.server, retry.reason)
	}
	return skillOfflineError{message: message}
}

// ReconnectSkill retries a broken connection or a retained one after its backoff.
// The location serializes this operation with other transitions for the server.
func (m *Manager) ReconnectSkill(ctx context.Context, skill Skill, readErr error) Skill {
	skill.owner = m.reconnectSkillConnection(ctx, skill.owner, readErr)
	return skill
}

func (m *Manager) reconnectSkillConnection(ctx context.Context, owner *skillConnection, readErr error) *skillConnection {
	name := owner.server
	m.mu.Lock()
	current := m.skills[name]
	server, configured := m.serverConfig(name)
	if current == nil || current.key != owner.key || !configured {
		m.mu.Unlock()
		return owner
	}
	retry := current.retry.Load()
	failed := m.status[name].Status == "failed"
	failure, _ := errors.AsType[skillOfflineError](readErr)
	broken := failure.transportFailed && current == owner && m.clients[name] == current.client
	due := failed && retry != nil && !time.Now().Before(retry.retryAt)
	m.mu.Unlock()
	if (!broken && !due) || ctx.Err() != nil {
		return current
	}
	m.connectOne(ctx, name, server)
	m.mu.Lock()
	if replacement := m.skills[name]; replacement != nil && replacement.key == current.key {
		current = replacement
	}
	m.mu.Unlock()
	return current
}

// ServerName identifies the configured server that owns the skill's descriptors.
func (skill Skill) ServerName() string { return skill.owner.server }
