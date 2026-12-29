CREATE TABLE IF NOT EXISTS project_settings (
    project_id    TEXT PRIMARY KEY NOT NULL REFERENCES project_catalog(project_id) ON DELETE CASCADE,
    icon_override TEXT,
    icon_color    TEXT,
    start_command TEXT
);
