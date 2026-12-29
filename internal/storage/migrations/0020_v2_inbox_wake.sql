CREATE TABLE IF NOT EXISTS session_v2_inbox_wake (
    inbox_id TEXT PRIMARY KEY REFERENCES session_v2_inbox(id) ON DELETE CASCADE
);
