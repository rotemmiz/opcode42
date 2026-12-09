-- V2 discoveries use the existing project IDs and leave V1 project metadata
-- intact. A V1 project that has never been resolved in V2 has no catalog row.
CREATE TABLE IF NOT EXISTS project_catalog (
    project_id    TEXT PRIMARY KEY NOT NULL REFERENCES project(id) ON DELETE CASCADE,
    canonical     TEXT NOT NULL,
    vcs           TEXT,
    time_created  INTEGER NOT NULL,
    time_updated  INTEGER NOT NULL,
    time_active   INTEGER NOT NULL,
    time_archived INTEGER,
    sandboxes     TEXT NOT NULL DEFAULT '[]'
);

CREATE INDEX IF NOT EXISTS project_catalog_activity_idx ON project_catalog(time_active DESC, project_id);

-- A linked checkout carries a strategy. A second main clone of the same project
-- is recorded independently and can become the canonical path.
CREATE TABLE IF NOT EXISTS project_checkout (
    project_id TEXT NOT NULL REFERENCES project_catalog(project_id) ON DELETE CASCADE,
    directory  TEXT NOT NULL,
    strategy   TEXT,
    PRIMARY KEY (project_id, directory)
);
