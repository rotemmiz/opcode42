CREATE TABLE IF NOT EXISTS v2_well_known (
    origin        TEXT PRIMARY KEY,
    time_created  INTEGER NOT NULL,
    manifest      TEXT NOT NULL,
    config        TEXT,
    credential_id TEXT
);
