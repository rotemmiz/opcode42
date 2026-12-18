package credential

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/credstore"
)

// ImportLegacy seeds native credentials once without changing the rollback file.
func (s *Store) ImportLegacy(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `INSERT INTO v2_credential_legacy_import (done) VALUES (1) ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	legacy := credstore.LoadFile()
	for _, sourceID := range slices.Sorted(maps.Keys(legacy)) {
		integration := strings.TrimRight(sourceID, "/")
		value, label := convertLegacy(integration, legacy[sourceID])
		if integration == "" || value == nil {
			continue
		}
		wire, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO v2_credential (id, integration_id, label, value, active, time_created)
			SELECT ?, ?, ?, ?, NULL, ? WHERE NOT EXISTS (SELECT 1 FROM v2_credential WHERE integration_id = ?)`,
			NewID(), integration, label, string(wire), time.Now().UnixMilli(), integration); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func convertLegacy(integration string, raw json.RawMessage) (map[string]any, string) {
	var from struct {
		Type, AccountID, EnterpriseURL string
		Key, Token, Access, Refresh    *string
		Expires                        *int64
		Metadata                       map[string]string
	}
	if json.Unmarshal(raw, &from) != nil {
		return nil, ""
	}
	switch from.Type {
	case "api":
		if from.Key != nil {
			result := map[string]any{"type": "key", "key": *from.Key}
			if from.Metadata != nil {
				result["metadata"] = from.Metadata
			}
			return result, "API key"
		}
	case "wellknown":
		if from.Token != nil {
			return map[string]any{"type": "key", "key": *from.Token}, "API key"
		}
	case "oauth":
		if from.Access == nil || from.Refresh == nil || from.Expires == nil || *from.Expires < 0 {
			return nil, ""
		}
		method := "oauth"
		switch integration {
		case "openai":
			method = "chatgpt-browser"
		case "github-copilot", "opencode", "xai":
			method = "device"
		}
		result := map[string]any{"type": "oauth", "methodID": method, "access": *from.Access,
			"refresh": *from.Refresh, "expires": *from.Expires}
		metadata := map[string]string{}
		if from.AccountID != "" {
			metadata["accountID"] = from.AccountID
		}
		if from.EnterpriseURL != "" {
			metadata["enterpriseUrl"] = from.EnterpriseURL
		}
		if len(metadata) != 0 {
			result["metadata"] = metadata
		}
		return result, "OAuth"
	}
	return nil, ""
}
