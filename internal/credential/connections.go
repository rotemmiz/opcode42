package credential

import "context"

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
		FROM v2_credential ORDER BY active DESC, time_created DESC, id DESC`)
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
