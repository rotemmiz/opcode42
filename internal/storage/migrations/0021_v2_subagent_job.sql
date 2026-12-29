CREATE TABLE IF NOT EXISTS session_v2_subagent_job (
    receipt_id   TEXT PRIMARY KEY,
    prompt_id    TEXT NOT NULL,
    child_id     TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
    parent_id    TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
    agent        TEXT NOT NULL,
    description  TEXT NOT NULL,
    started      INTEGER NOT NULL,
    cancelled_at INTEGER
);

CREATE INDEX IF NOT EXISTS session_v2_subagent_job_child ON session_v2_subagent_job(child_id, started, receipt_id);
CREATE UNIQUE INDEX IF NOT EXISTS session_v2_subagent_job_running
    ON session_v2_subagent_job(child_id) WHERE cancelled_at IS NULL;
