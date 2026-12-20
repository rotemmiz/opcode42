package credential

import (
	"context"
	"database/sql"
	"errors"
)

// Connection identifies a saved credential without accessing its secret value.
type Connection struct {
	ID     string
	Label  string
	Method string
}

// Connections lists each integration's saved connections with its selected credential first.
func (s *Store) Connections(ctx context.Context) (map[string][]Connection, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT integration_id, id, label, json_extract(value, '$.type')
		FROM v2_credential ORDER BY COALESCE(active, 1) DESC, time_created DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := make(map[string][]Connection)
	for rows.Next() {
		var integrationID string
		var item Connection
		if err := rows.Scan(&integrationID, &item.ID, &item.Label, &item.Method); err != nil {
			return nil, err
		}
		result[integrationID] = append(result[integrationID], item)
	}
	return result, rows.Err()
}

// OAuthConnection contains routing metadata for a selected OAuth credential.
type OAuthConnection struct {
	MethodID  string
	AccountID *string
}

// SelectedOAuthConnection reads the selected method and account without reading tokens.
func (s *Store) SelectedOAuthConnection(ctx context.Context, integration string) (*OAuthConnection, error) {
	var connection OAuthConnection
	err := s.db.QueryRowContext(ctx, `
		SELECT json_extract(value, '$.methodID'),
			CASE WHEN json_type(value, '$.metadata.accountID') = 'text' THEN json_extract(value, '$.metadata.accountID') END
		FROM v2_credential WHERE integration_id = ? AND active IS NOT 0 AND json_extract(value, '$.type') = 'oauth'`, integration).
		Scan(&connection.MethodID, &connection.AccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &connection, nil
}
