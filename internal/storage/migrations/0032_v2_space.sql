CREATE TABLE IF NOT EXISTS space_v2 (
    space TEXT NOT NULL,
    key TEXT NOT NULL,
    value TEXT,
    revision INTEGER NOT NULL,
    PRIMARY KEY (space, key)
) WITHOUT ROWID;

CREATE UNIQUE INDEX IF NOT EXISTS space_v2_revision ON space_v2 (space, revision);
CREATE INDEX IF NOT EXISTS space_v2_live ON space_v2 (space, revision) WHERE value IS NOT NULL;
CREATE INDEX IF NOT EXISTS space_v2_tombstone ON space_v2 (space, revision) WHERE value IS NULL;

-- The empty space name is reserved for the daemon's epoch.
CREATE TABLE IF NOT EXISTS space_meta_v2 (
    space TEXT PRIMARY KEY,
    epoch TEXT,
    floor INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
