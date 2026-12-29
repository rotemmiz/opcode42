package mcp

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rotemmiz/opcode42/internal/storage"
)

const skillListingTTL = 30 * 24 * time.Hour

// WithSkillCache keeps listed MCP metadata in the daemon database between runs.
func (m *Manager) WithSkillCache(db *storage.DB, directory string) *Manager {
	m.skillDB = db
	m.skillDirectory = directory
	return m
}

func (m *Manager) skillCacheKey(server Server) string {
	var credential string
	if server.Type == "remote" && !server.oauthDisabled() {
		if entry, ok := getAuthEntry(server.Name); ok && entry.Tokens != nil && entry.Tokens.AccessToken != "" {
			credential = entry.Tokens.RefreshToken
			if credential == "" {
				credential = entry.Tokens.AccessToken
			}
		}
	}
	// Scope entries to the effective target and credential. Store only the hash.
	identity := struct {
		Location, Name, Type, URL, Cwd, Credential string
		Command                                    []string
		Environment, Headers                       map[string]string
	}{m.skillDirectory, server.Name, server.Type, server.URL, server.Directory, credential,
		server.Command, server.Environment, server.Headers}
	encoded, _ := json.Marshal(identity)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func (m *Manager) readSkillListing(ctx context.Context, key string) []json.RawMessage {
	if m.skillDB == nil || ctx.Err() != nil {
		return nil
	}
	var data []byte
	err := m.skillDB.QueryRowContext(ctx, `
		SELECT entries FROM v2_mcp_skill_cache WHERE cache_key = ? AND saved_at >= ?`,
		key, time.Now().Add(-skillListingTTL).UnixMilli()).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	var entries []json.RawMessage
	if err == nil {
		err = json.Unmarshal(data, &entries)
	}
	if err != nil && ctx.Err() == nil {
		slog.Warn("load retained MCP skill listing", "error", err)
	}
	return entries
}

func (m *Manager) saveSkillListing(ctx context.Context, key string, entries []listedSkill) {
	if m.skillDB == nil || ctx.Err() != nil {
		return
	}
	data, err := json.Marshal(entries)
	if err == nil {
		_, err = m.skillDB.ExecContext(ctx, `
			INSERT INTO v2_mcp_skill_cache (cache_key, saved_at, entries) VALUES (?, ?, ?)
			ON CONFLICT(cache_key) DO UPDATE SET saved_at = excluded.saved_at, entries = excluded.entries`,
			key, time.Now().UnixMilli(), string(data))
	}
	if err != nil && ctx.Err() == nil {
		slog.Warn("save MCP skill listing", "error", err)
	}
}
