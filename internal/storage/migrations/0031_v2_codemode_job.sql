CREATE TABLE IF NOT EXISTS session_v2_codemode_job (
    id           TEXT PRIMARY KEY,
    session_id   TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
    owner_pid    INTEGER NOT NULL,
    owner_start  TEXT NOT NULL,
    started      INTEGER NOT NULL,
    backgrounded INTEGER NOT NULL DEFAULT 0,
    status       TEXT NOT NULL DEFAULT 'running',
    completed    INTEGER,
    notice       TEXT NOT NULL DEFAULT ''
);
