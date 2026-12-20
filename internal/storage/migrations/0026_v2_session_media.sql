CREATE TABLE IF NOT EXISTS session_v2_media (
    hash TEXT PRIMARY KEY,
    mime TEXT NOT NULL,
    data BLOB NOT NULL
);

CREATE TABLE IF NOT EXISTS session_v2_media_ref (
    hash TEXT NOT NULL REFERENCES session_v2_media(hash),
    message_id TEXT REFERENCES session_transcript(id) ON DELETE CASCADE,
    inbox_id TEXT REFERENCES session_v2_inbox(id) ON DELETE CASCADE,
    CHECK ((message_id IS NULL) <> (inbox_id IS NULL)),
    UNIQUE (message_id, hash),
    UNIQUE (inbox_id, hash)
);

CREATE INDEX IF NOT EXISTS session_v2_media_ref_hash ON session_v2_media_ref(hash);

CREATE TRIGGER IF NOT EXISTS session_v2_media_collect AFTER DELETE ON session_v2_media_ref
BEGIN
    DELETE FROM session_v2_media WHERE hash = OLD.hash
        AND NOT EXISTS (SELECT 1 FROM session_v2_media_ref WHERE hash = OLD.hash);
END;
