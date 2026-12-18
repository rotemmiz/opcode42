package tui

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	tea "charm.land/bubbletea/v2"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

type nativePermissionsMsg struct {
	client   *openv2.Client
	location string
	revision uint64
	pending  []openv2.PermissionRequest
	err      error
}

type nativePermissionRepliedMsg struct {
	client  *openv2.Client
	request Permission
	err     error
}

func (m Model) requestNativePermissions() tea.Cmd {
	if m.native == nil || m.cfg.SessionID == "" {
		return nil
	}
	location := m.promptDirectory()
	return func() tea.Msg {
		pending, err := m.native.Permissions(m.ctx, location)
		return nativePermissionsMsg{client: m.native, location: location, revision: m.nativePermissionRevision,
			pending: pending, err: err}
	}
}

func nativePermission(row openv2.PermissionRequest) Permission {
	return Permission{ID: row.ID, SessionID: row.SessionID, Permission: row.Action,
		Patterns: row.Resources, Always: row.Save, Metadata: row.Metadata}
}

func (m Model) nativePermissionsResult(msg nativePermissionsMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native || msg.location != m.promptDirectory() || msg.err != nil {
		return m, nil
	}
	if msg.revision != m.nativePermissionRevision {
		return m, m.requestNativePermissions()
	}
	permissions := make([]Permission, 0, len(msg.pending))
	for _, row := range msg.pending {
		permissions = upsertByID(permissions, nativePermission(row), func(item Permission) string { return item.ID })
	}
	m.store.permissions = permissions
	m.store.version++
	return m.rerenderFull(), nil
}

func (m Model) permissionReply(request Permission, decision, message string) tea.Cmd {
	if m.native == nil {
		return nil
	}
	return func() tea.Msg {
		err := m.native.ReplyPermission(m.ctx, request.SessionID, request.ID, openv2.PermissionDecision(decision),
			strings.TrimSpace(message))
		return nativePermissionRepliedMsg{client: m.native, request: request, err: err}
	}
}

func (m Model) nativePermissionReplied(msg nativePermissionRepliedMsg) (tea.Model, tea.Cmd) {
	if msg.client != m.native {
		return m, nil
	}
	m.permState = permSetReplying(m.permState, false)
	var status *openv2.HTTPError
	if errors.As(msg.err, &status) && status.StatusCode == http.StatusNotFound {
		// Refresh the list before treating a vanished request as settled.
		return m.rerenderChrome(), m.requestNativePermissions()
	}
	if msg.err != nil {
		m.status = "permission reply failed (try again): " + msg.err.Error()
		return m.rerenderChrome(), nil
	}
	m.permState = newPermissionState()
	m.permRequestID = ""
	m.store.permissions = removeByID(m.store.permissions, msg.request.ID, func(item Permission) string { return item.ID })
	m.store.version++
	return m.rerenderFull(), nil
}

func (m Model) nativePermissionFrame(event openv2.Event) (Model, tea.Cmd) {
	var replyCmd tea.Cmd
	switch event.Type {
	case "permission.asked":
		var row openv2.PermissionRequest
		if json.Unmarshal(event.Data, &row) != nil || row.ID == "" || !m.pendingScopeIDs()[row.SessionID] {
			return m, nil
		}
		permission := nativePermission(row)
		m.store.permissions = upsertByID(m.store.permissions, permission, func(item Permission) string { return item.ID })
		if m.cfg.AutoPermissions {
			replyCmd = m.permissionReply(permission, "once", "")
		} else if m.immersive.sound {
			replyCmd = bellCmd()
		}
	case "permission.replied":
		var reply struct {
			SessionID string `json:"sessionID"`
			RequestID string `json:"requestID"`
		}
		if json.Unmarshal(event.Data, &reply) != nil || reply.RequestID == "" || !m.pendingScopeIDs()[reply.SessionID] {
			return m, nil
		}
		m.store.permissions = removeByID(m.store.permissions, reply.RequestID, func(item Permission) string { return item.ID })
	default:
		return m, nil
	}
	m.nativePermissionRevision++
	m.store.version++
	return m.rerenderFull(), replyCmd
}
