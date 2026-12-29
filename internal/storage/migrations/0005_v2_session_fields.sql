-- Preserve V2-only values without changing the V1 session schema or its scans.
CREATE TABLE IF NOT EXISTS session_v2_fields (
    session_id    TEXT PRIMARY KEY REFERENCES session(id) ON DELETE CASCADE,
    title_present INTEGER NOT NULL CHECK (title_present IN (0, 1)),
    model_variant TEXT,
    metadata      TEXT,
    permissions   TEXT,
    outcome       TEXT,
    time_created  REAL,
    time_busy     REAL,
    time_idle     REAL,
    time_viewed   REAL,
    time_archived REAL
);

-- Legacy write paths can still rename and archive sessions born through V2.
CREATE TRIGGER IF NOT EXISTS session_v2_fields_from_title AFTER UPDATE OF title ON session
BEGIN
    UPDATE session_v2_fields SET title_present = 1 WHERE session_id = NEW.id;
END;

CREATE TRIGGER IF NOT EXISTS session_v2_fields_from_archive AFTER UPDATE OF time_archived ON session
BEGIN
    UPDATE session_v2_fields SET time_archived = NULL WHERE session_id = NEW.id;
END;
