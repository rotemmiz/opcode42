CREATE TABLE IF NOT EXISTS session_v2_image_job (
    id           TEXT PRIMARY KEY,
    session_id   TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
    receipt_id   TEXT NOT NULL,
    title        TEXT NOT NULL,
    path         TEXT NOT NULL,
    model        TEXT NOT NULL,
    owner_pid    INTEGER NOT NULL,
    owner_start  TEXT NOT NULL,
    started      INTEGER NOT NULL,
    status       TEXT NOT NULL DEFAULT 'running',
    completed    INTEGER,
    notice       TEXT NOT NULL DEFAULT ''
);
