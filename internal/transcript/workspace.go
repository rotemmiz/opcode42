package transcript

import (
	"context"
	"encoding/json"
)

// WorkspaceEntry carries the boundaries and snapshot metadata used by diffs
// and revert without loading message text, attachments, or tool output.
type WorkspaceEntry struct {
	ID, Type                     string
	Snapshot                     json.RawMessage
	Completed                    bool
	Directory, PreviousDirectory string
}

// WorkspaceTimeline returns the workspace metadata in transcript order.
func (s *Store) WorkspaceTimeline(ctx context.Context, sessionID string) ([]WorkspaceEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, type,
			CASE WHEN type = 'assistant' THEN json_extract(native, '$.snapshot') END,
			CASE WHEN type = 'assistant' THEN json_extract(native, '$.time.completed') IS NOT NULL ELSE 0 END,
			CASE WHEN type = 'location-switched' THEN COALESCE(json_extract(native, '$.location.directory'), '') ELSE '' END,
			CASE WHEN type = 'location-switched' THEN COALESCE(json_extract(native, '$.previous.location.directory'), '') ELSE '' END
		FROM session_transcript WHERE session_id = ? ORDER BY sequence`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var entries []WorkspaceEntry
	for rows.Next() {
		var entry WorkspaceEntry
		var snapshot []byte
		if err := rows.Scan(&entry.ID, &entry.Type, &snapshot, &entry.Completed, &entry.Directory, &entry.PreviousDirectory); err != nil {
			return nil, err
		}
		entry.Snapshot = snapshot
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
