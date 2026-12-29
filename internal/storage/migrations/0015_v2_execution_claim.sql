CREATE TABLE IF NOT EXISTS session_v2_execution_claim (
    session_id  TEXT PRIMARY KEY REFERENCES session(id) ON DELETE CASCADE,
    id          TEXT NOT NULL,
    owner_pid   INTEGER NOT NULL,
    owner_start TEXT NOT NULL,
    attempts    INTEGER NOT NULL,
    restart_id  TEXT NOT NULL
);

-- Older listeners still project terminal executions when reopening the
-- upgraded database. Their terminal can release an outstanding claim too.
CREATE TRIGGER IF NOT EXISTS session_v2_execution_claim_idle
AFTER UPDATE OF time_idle ON session_v2_fields
BEGIN
    DELETE FROM session_v2_execution_claim WHERE session_id = NEW.session_id;
END;
