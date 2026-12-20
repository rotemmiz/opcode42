-- V2 session creation is sequence zero. A missing counter therefore starts
-- from zero, and deleting the aggregate clears its sequence.
CREATE TABLE IF NOT EXISTS session_v2_sequence (
    session_id TEXT PRIMARY KEY REFERENCES session(id) ON DELETE CASCADE,
    last_seq   INTEGER NOT NULL CHECK (last_seq >= 0)
);

-- Imported records occupy a sequence per record even though the import only
-- publishes the creation event.
INSERT INTO session_v2_sequence (session_id, last_seq)
SELECT session_id, COUNT(*) FROM session_transcript
WHERE native IS NOT NULL
GROUP BY session_id
ON CONFLICT(session_id) DO NOTHING;

CREATE INDEX IF NOT EXISTS session_parent_idx ON session(parent_id);
