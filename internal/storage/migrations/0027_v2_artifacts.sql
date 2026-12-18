CREATE TABLE IF NOT EXISTS artifact_v2 (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    directory TEXT NOT NULL,
    provider_key TEXT NOT NULL DEFAULT '',
    info TEXT NOT NULL CHECK (json_type(info) = 'object'),
    files TEXT NOT NULL CHECK (json_type(files) = 'object')
);
CREATE INDEX IF NOT EXISTS artifact_v2_project ON artifact_v2 (
    project_id, json_extract(info, '$.time.updated') DESC, id DESC
);
