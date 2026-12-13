CREATE TABLE IF NOT EXISTS v1_export_import (
    digest      TEXT PRIMARY KEY NOT NULL,
    total       INTEGER NOT NULL CHECK (total >= 0),
    imported    INTEGER NOT NULL DEFAULT 0 CHECK (imported BETWEEN 0 AND total),
    byte_offset INTEGER NOT NULL DEFAULT 0 CHECK (byte_offset >= 0)
);
