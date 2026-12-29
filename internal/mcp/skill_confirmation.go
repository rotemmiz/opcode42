package mcp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var skillURIScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// ParseSkillAddress recognizes a SKILL.md URI qualified by a configured server name.
func ParseSkillAddress(value string) (server, uri string, ok bool) {
	server, uri, _ = strings.Cut(value, ":")
	return server, uri, server != "" && strings.HasSuffix(uri, "/SKILL.md") && skillURIScheme.MatchString(uri)
}

func skillPath(uri string) []string {
	if prefix := skillURIScheme.FindString(uri); prefix != "" {
		uri, _ = strings.CutPrefix(uri, prefix+"//")
	}
	return strings.Split(strings.TrimSuffix(uri, "/SKILL.md"), "/")
}

// URI is the manifest URI on the server. It is separate from the catalog ID.
func (skill Skill) URI() string { return skill.uri }

// ConfirmSkill finds a known URI or asks its configured server to confirm it.
// The location serializes confirmation with connection transitions for that server.
func (m *Manager) ConfirmSkill(ctx, lifetime context.Context, server, uri string, allowed func(string) bool) (Skill, error) {
	m.mu.Lock()
	current := m.skills[server]
	_, configured := m.serverConfig(server)
	status := m.status[server]
	m.mu.Unlock()
	if !configured {
		return Skill{}, fmt.Errorf("MCP server not found: %s", server)
	}
	if current == nil {
		switch status.Status {
		case "disabled":
			return Skill{}, skillOfflineError{message: fmt.Sprintf("MCP server %q is disabled.", server)}
		case "connected":
			return Skill{}, fmt.Errorf("MCP server %q does not offer skills", server)
		case "failed":
			return Skill{}, skillOfflineError{message: fmt.Sprintf("MCP server %q is not connected: %s. Reconnect it from /mcps.", server, status.Error)}
		default:
			return Skill{}, skillOfflineError{message: fmt.Sprintf("MCP server %q is not connected.", server)}
		}
	}
	skill, err := m.confirmSkill(ctx, current, uri, allowed)
	if errors.Is(err, ErrSkillOffline) && ctx.Err() == nil {
		replacement := m.reconnectSkillConnection(lifetime, current, err)
		if replacement != current {
			return m.confirmSkill(ctx, replacement, uri, allowed)
		}
	}
	return skill, err
}

func (m *Manager) confirmSkill(ctx context.Context, current *skillConnection, uri string, allowed func(string) bool) (Skill, error) {
	m.mu.Lock()
	known := current.skillAtURI(uri)
	revision := current.revision
	m.mu.Unlock()
	if known.ID != "" {
		return known, nil
	}
	if current.client == nil || current.ctx.Err() != nil {
		return Skill{}, current.offlineError()
	}
	ctx, cancel := context.WithTimeout(ctx, current.execution)
	defer cancel()
	stop := context.AfterFunc(current.ctx, cancel)
	defer stop()
	var result struct {
		Skill listedSkill `json:"skill"`
	}
	if err := current.request(ctx, "skills/get", map[string]string{"uri": uri}, &result); err != nil {
		return Skill{}, err
	}
	entry := result.Skill
	if entry.URI != uri {
		return Skill{}, fmt.Errorf("skills/get for %s returned %s", uri, entry.URI)
	}
	path := skillPath(uri)
	if name, segment := entry.Frontmatter.Name, path[len(path)-1]; name != segment {
		return Skill{}, fmt.Errorf("skills/get returned an invalid entry for %s: frontmatter name %q must match the last path segment %q", uri, name, segment)
	}
	if entry.Resources == nil {
		return Skill{}, nil
	}
	confirmed, ok := current.parse(entry)
	if !ok {
		return Skill{}, fmt.Errorf("skills/get returned an invalid entry for %[1]s: resources must include %[1]s", uri)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.skills[current.server] != current || current.ctx.Err() != nil {
		return Skill{}, current.offlineError()
	}
	if err := ctx.Err(); err != nil {
		return Skill{}, err
	}
	if known := current.skillAtURI(confirmed.uri); known.ID != "" {
		return known, nil
	}
	if current.revision != revision {
		return Skill{}, errors.New("MCP skill listing changed during confirmation")
	}
	confirmed.ID = skillIDPrefix(current.server) + strings.Join(path, ".")
	if strings.ContainsAny(confirmed.ID, "/\\\x00") || !allowed(confirmed.ID) {
		return Skill{}, nil
	}
	current.confirmed = append(current.confirmed, confirmed)
	return confirmed, nil
}

// Caller holds the Manager lock. Listed entries take priority over confirmations.
func (connection *skillConnection) skillAtURI(uri string) Skill {
	for _, group := range [][]Skill{connection.entries, connection.confirmed} {
		for _, skill := range group {
			if skill.uri == uri {
				return skill
			}
		}
	}
	return Skill{}
}
