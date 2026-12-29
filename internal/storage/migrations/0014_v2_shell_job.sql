CREATE TABLE IF NOT EXISTS session_v2_shell_job (
    shell_id    TEXT PRIMARY KEY,
    session_id  TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
    receipt_id  TEXT NOT NULL UNIQUE,
    command     TEXT NOT NULL,
    created     INTEGER NOT NULL,
    owner_pid   INTEGER NOT NULL,
    owner_start TEXT NOT NULL,
    cancelled   INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS session_v2_shell_job_session_idx ON session_v2_shell_job(session_id);

-- A completion transfers ownership to the inbox, including when an older
-- listener takes over a retained pipe during rollback.
CREATE TRIGGER IF NOT EXISTS session_v2_shell_job_receipt
AFTER INSERT ON session_v2_inbox
WHEN NEW.type = 'synthetic'
BEGIN
    DELETE FROM session_v2_shell_job WHERE receipt_id = NEW.id AND session_id = NEW.session_id;
END;
