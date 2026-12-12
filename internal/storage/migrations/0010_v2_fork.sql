-- Fork provenance survives deletion of the original session or its history.
CREATE TABLE IF NOT EXISTS session_v2_fork (
    session_id TEXT PRIMARY KEY REFERENCES session(id) ON DELETE CASCADE,
    fork       TEXT NOT NULL CHECK (json_type(fork) = 'object')
);

-- A message keeps the aggregate event sequence that first projected it.
CREATE TABLE IF NOT EXISTS session_transcript_event_sequence (
    message_id     TEXT PRIMARY KEY REFERENCES session_transcript(id) ON DELETE CASCADE,
    event_sequence INTEGER NOT NULL CHECK (event_sequence > 0)
);
