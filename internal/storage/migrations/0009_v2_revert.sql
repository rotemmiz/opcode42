CREATE TABLE IF NOT EXISTS session_v2_revert (
    session_id TEXT PRIMARY KEY REFERENCES session(id) ON DELETE CASCADE,
    revert     TEXT NOT NULL CHECK (json_type(revert) = 'object')
);
