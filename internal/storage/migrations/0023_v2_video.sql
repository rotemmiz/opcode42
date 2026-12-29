CREATE TABLE IF NOT EXISTS video_v2 (
    id          TEXT PRIMARY KEY NOT NULL,
    model       TEXT NOT NULL,
    remote_id   TEXT NOT NULL,
    created     INTEGER NOT NULL,
    finished    INTEGER,
    reason      TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    blobs       TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE IF NOT EXISTS video_v2_leader (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    owner     TEXT NOT NULL,
    expires   INTEGER NOT NULL
);
