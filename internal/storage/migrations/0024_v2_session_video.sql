CREATE TABLE IF NOT EXISTS video_v2_session (
    video_id    TEXT PRIMARY KEY NOT NULL REFERENCES video_v2(id) ON DELETE CASCADE,
    session_id  TEXT NOT NULL,
    location    TEXT NOT NULL,
    attachment  TEXT
);
