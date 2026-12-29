CREATE TABLE IF NOT EXISTS v2_machine_identity (
    id   INTEGER PRIMARY KEY CHECK (id = 1),
    seed BLOB NOT NULL CHECK (length(seed) = 32)
);

CREATE TABLE IF NOT EXISTS v2_machine (
    id            TEXT PRIMARY KEY,
    key           BLOB UNIQUE CHECK (key IS NULL OR length(key) = 32),
    invite        BLOB UNIQUE CHECK (invite IS NULL OR length(invite) = 32),
    expires       INTEGER,
    replace       INTEGER NOT NULL DEFAULT 0
);
