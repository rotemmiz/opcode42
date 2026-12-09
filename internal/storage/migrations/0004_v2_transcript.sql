-- Transcript order comes from the first insert, including for legacy messages
-- registered here and for new legacy messages written by the running daemon.
CREATE TABLE IF NOT EXISTS session_transcript (
    sequence          INTEGER PRIMARY KEY AUTOINCREMENT,
    id                TEXT NOT NULL UNIQUE,
    session_id        TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
    type              TEXT NOT NULL CHECK (type IN (
        'agent-switched', 'model-switched', 'location-switched', 'user', 'synthetic',
        'system', 'skill', 'shell', 'assistant', 'compaction', 'idle'
    )),
    native            TEXT,
    legacy_message_id TEXT UNIQUE REFERENCES message(id) ON DELETE CASCADE,
    CHECK (CASE
        WHEN native IS NULL THEN legacy_message_id IS id
        WHEN json_valid(native) THEN legacy_message_id IS NULL
            AND substr(id, 1, 4) = 'msg_'
            AND json_type(native) = 'object'
            AND json_extract(native, '$.id') IS id
            AND json_extract(native, '$.type') IS type
        ELSE 0
    END)
);

CREATE INDEX IF NOT EXISTS session_transcript_order_idx ON session_transcript(session_id, sequence);
CREATE INDEX IF NOT EXISTS session_transcript_type_order_idx ON session_transcript(session_id, type, sequence);

INSERT INTO session_transcript (id, session_id, type, legacy_message_id)
SELECT message.id, message.session_id, message.role, message.id FROM message
WHERE NOT EXISTS (SELECT 1 FROM session_transcript WHERE legacy_message_id = message.id)
ORDER BY message.session_id, message.time_created, message.id;

CREATE TRIGGER IF NOT EXISTS session_transcript_from_message_insert AFTER INSERT ON message
BEGIN
    INSERT INTO session_transcript (id, session_id, type, legacy_message_id)
    VALUES (NEW.id, NEW.session_id, NEW.role, NEW.id);
END;

CREATE TRIGGER IF NOT EXISTS session_transcript_from_message_role AFTER UPDATE OF role ON message
WHEN NEW.role IS NOT OLD.role
BEGIN
    UPDATE session_transcript SET type = NEW.role WHERE legacy_message_id = NEW.id;
END;

CREATE TRIGGER IF NOT EXISTS session_transcript_immutable_identity BEFORE UPDATE ON session_transcript
WHEN NEW.sequence IS NOT OLD.sequence OR NEW.id IS NOT OLD.id
    OR NEW.session_id IS NOT OLD.session_id OR NEW.legacy_message_id IS NOT OLD.legacy_message_id
BEGIN
    SELECT RAISE(ABORT, 'transcript identity is immutable');
END;
