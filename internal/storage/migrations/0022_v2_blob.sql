CREATE TABLE IF NOT EXISTS blob_v2 (
    id            TEXT PRIMARY KEY NOT NULL,
    session_id    TEXT,
    hash          TEXT NOT NULL,
    mime          TEXT NOT NULL,
    bytes         INTEGER NOT NULL,
    name          TEXT,
    width         INTEGER,
    height        INTEGER,
    duration_ms   INTEGER,
    metadata      TEXT,
    time_created  INTEGER NOT NULL,
    time_updated  INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS blob_v2_hash_idx ON blob_v2(hash);
CREATE INDEX IF NOT EXISTS blob_v2_session_idx
    ON blob_v2(session_id, time_created) WHERE session_id IS NOT NULL;
