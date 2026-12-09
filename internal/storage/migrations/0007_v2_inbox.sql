-- Store pending inputs across restarts in their original admission order.
CREATE TABLE IF NOT EXISTS session_v2_inbox (
    sequence   INTEGER PRIMARY KEY AUTOINCREMENT,
    id         TEXT NOT NULL UNIQUE CHECK (substr(id, 1, 4) = 'msg_'),
    session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
    type       TEXT NOT NULL CHECK (type IN ('user', 'synthetic', 'compaction', 'move')),
    created    INTEGER NOT NULL,
    payload    TEXT NOT NULL CHECK (json_type(payload) = 'object'),
    delivery   TEXT NOT NULL CHECK (delivery IN ('steer', 'queue'))
);

CREATE INDEX IF NOT EXISTS session_v2_inbox_session_idx ON session_v2_inbox(session_id, sequence);
