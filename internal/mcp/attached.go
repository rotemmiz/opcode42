package mcp

import (
	"context"
	"slices"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

const attachedExecutionTimeout = 10 * time.Minute

type attachedClient struct {
	conn
	tools   []mcp.Tool
	refresh chan struct{}
}

func (client *attachedClient) relist() {
	select {
	case client.refresh <- struct{}{}:
	default:
	}
}

// Attach negotiates an incoming peer and makes its tools available until detach.
// The socket handler owns the connection and cancels ctx when it ends.
func (m *Manager) Attach(ctx context.Context, name string, c conn) (detach func(), err error) {
	client := &attachedClient{conn: c, refresh: make(chan struct{}, 1)}
	c.OnNotification(func(notification mcp.JSONRPCNotification) {
		if notification.Method == mcp.MethodNotificationToolsListChanged {
			client.relist()
		}
	})
	if err := c.Start(ctx); err != nil {
		return nil, err
	}
	startup, cancelStartup := context.WithTimeout(ctx, defaultTimeout)
	defer cancelStartup()
	init, err := initializeServer(startup, c, false)
	if err != nil {
		return nil, err
	}
	if init.Capabilities.Tools != nil {
		list, err := c.ListTools(startup, mcp.ListToolsRequest{})
		if err != nil {
			return nil, err
		}
		client.tools = list.Tools
	}

	m.mu.Lock()
	if m.closed || ctx.Err() != nil {
		m.mu.Unlock()
		return nil, context.Canceled
	}
	if m.attached == nil {
		m.attached = make(map[string][]*attachedClient)
	}
	m.attached[name] = append(m.attached[name], client)
	m.mu.Unlock()

	watch, cancel := context.WithCancel(ctx)
	go m.watchAttached(watch, name, client)
	return func() {
		cancel()
		m.detachClient(name, client)
	}, nil
}

// Caller holds m.mu. Older peers can resume serving tools if the newest leaves.
func (m *Manager) activeClient(name string) *attachedClient {
	stack := m.attached[name]
	if len(stack) == 0 {
		return nil
	}
	return stack[len(stack)-1]
}

func (m *Manager) detachClient(name string, client *attachedClient) {
	m.mu.Lock()
	wasActive := m.activeClient(name) == client
	stack := slices.DeleteFunc(m.attached[name], func(peer *attachedClient) bool { return peer == client })
	if len(stack) == 0 {
		delete(m.attached, name)
	} else {
		m.attached[name] = stack
	}
	next := m.activeClient(name)
	m.mu.Unlock()
	if wasActive && next != nil {
		next.relist()
	}
}

func (m *Manager) watchAttached(ctx context.Context, name string, client *attachedClient) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-client.refresh:
			m.refreshAttached(ctx, name, client)
		}
	}
}

func (m *Manager) refreshAttached(ctx context.Context, name string, client *attachedClient) {
	m.mu.Lock()
	active := m.activeClient(name) == client
	m.mu.Unlock()
	if !active {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list, err := client.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		return
	}
	m.mu.Lock()
	if m.activeClient(name) == client {
		client.tools = list.Tools
	}
	m.mu.Unlock()
}
