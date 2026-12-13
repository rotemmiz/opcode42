CREATE TABLE IF NOT EXISTS v2_credential (
    id             TEXT PRIMARY KEY NOT NULL,
    integration_id TEXT NOT NULL,
    label          TEXT NOT NULL,
    value          TEXT NOT NULL CHECK (json_valid(value)),
    active         INTEGER CHECK (active IN (0, 1)),
    time_created   INTEGER NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS v2_credential_active ON v2_credential(integration_id) WHERE active IS NOT 0;
CREATE INDEX IF NOT EXISTS v2_credential_integration ON v2_credential(integration_id, time_created, id);

CREATE TABLE IF NOT EXISTS v2_credential_legacy_import (
    done INTEGER PRIMARY KEY CHECK (done = 1)
);
