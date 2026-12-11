package pluginbridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

func (host *V2Host) callback(ctx context.Context, directory string, prompt V2PluginPrompt, method string, raw json.RawMessage) (any, error) {
	var call struct {
		PluginID string            `json:"pluginID"`
		Args     []json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(raw, &call); err != nil {
		return nil, err
	}
	if call.PluginID == "" || len(call.Args) == 0 {
		return nil, errors.New("plugin callback requires an ID and arguments")
	}
	if method == "session.prompt" && prompt != nil {
		var owner json.RawMessage
		if len(call.Args) > 1 {
			owner = call.Args[1]
		}
		return prompt(ctx, directory, call.Args[0], owner)
	}
	if method == "storage.scan" {
		return host.scanStorage(ctx, call.PluginID, call.Args[0])
	}
	var key *string
	if err := json.Unmarshal(call.Args[0], &key); err != nil || key == nil {
		return nil, errors.New("plugin storage requires a string key")
	}
	switch method {
	case "storage.get":
		var value string
		err := host.db.QueryRowContext(ctx, `SELECT value FROM v2_plugin_storage WHERE plugin_id = ? AND key = ?`, call.PluginID, *key).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return json.RawMessage(value), err
	case "storage.set":
		if len(call.Args) != 2 {
			return nil, errors.New("plugin storage.set requires a value")
		}
		_, err := host.db.ExecContext(ctx, `INSERT INTO v2_plugin_storage (plugin_id, key, value) VALUES (?, ?, ?)
			ON CONFLICT(plugin_id, key) DO UPDATE SET value = excluded.value`, call.PluginID, *key, string(call.Args[1]))
		return nil, err
	case "storage.remove":
		_, err := host.db.ExecContext(ctx, `DELETE FROM v2_plugin_storage WHERE plugin_id = ? AND key = ?`, call.PluginID, *key)
		return nil, err
	default:
		return nil, fmt.Errorf("unknown plugin callback %q", method)
	}
}

func (host *V2Host) scanStorage(ctx context.Context, pluginID string, input json.RawMessage) (any, error) {
	var options struct{ Prefix string }
	if err := json.Unmarshal(input, &options); err != nil {
		return nil, err
	}
	rows, err := host.db.QueryContext(ctx, `SELECT key, value FROM v2_plugin_storage
		WHERE plugin_id = ? AND substr(key, 1, length(?)) = ? ORDER BY key`, pluginID, options.Prefix, options.Prefix)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type entry struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	entries := []entry{}
	for rows.Next() {
		var e entry
		var value string
		if err := rows.Scan(&e.Key, &value); err != nil {
			return nil, err
		}
		e.Value = json.RawMessage(value)
		entries = append(entries, e)
	}
	return map[string][]entry{"entries": entries}, rows.Err()
}
