-- Pending requests live with the location runtime. Only project grants survive restart.
CREATE TABLE IF NOT EXISTS v2_permission_saved (
    id           TEXT PRIMARY KEY NOT NULL,
    project_id   TEXT NOT NULL REFERENCES project(id) ON DELETE CASCADE,
    action       TEXT NOT NULL,
    resource     TEXT NOT NULL,
    time_created INTEGER NOT NULL,
    time_updated INTEGER NOT NULL,
    UNIQUE (project_id, action, resource)
);
