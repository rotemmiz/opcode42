-- A session migrated from V1 can project its first V2 message at sequence zero.
CREATE TABLE session_transcript_event_sequence_v2 (
    message_id     TEXT PRIMARY KEY REFERENCES session_transcript(id) ON DELETE CASCADE,
    event_sequence INTEGER NOT NULL CHECK (event_sequence >= 0)
);

INSERT INTO session_transcript_event_sequence_v2 (message_id, event_sequence)
SELECT message_id, event_sequence FROM session_transcript_event_sequence;

DROP TABLE session_transcript_event_sequence;
ALTER TABLE session_transcript_event_sequence_v2 RENAME TO session_transcript_event_sequence;
