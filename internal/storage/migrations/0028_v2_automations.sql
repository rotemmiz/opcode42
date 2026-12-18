CREATE TABLE IF NOT EXISTS automation_v2 (
    id      TEXT PRIMARY KEY,
    info    TEXT NOT NULL,
    shell   TEXT,
    cwd     TEXT,
    retry   INTEGER,
    wake_at INTEGER GENERATED ALWAYS AS (
        CASE WHEN json_extract(info, '$.status') = 'active' THEN
          coalesce(retry, json_extract(info, '$.nextDueAt'))
        END
    ) VIRTUAL
);

CREATE INDEX IF NOT EXISTS automation_v2_wake ON automation_v2(wake_at) WHERE wake_at IS NOT NULL;
