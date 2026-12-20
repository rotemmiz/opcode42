CREATE TABLE IF NOT EXISTS session_v2_instruction_entry (
    session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
    key        TEXT NOT NULL,
    value      TEXT CHECK (value IS NULL OR json_valid(value)),
    PRIMARY KEY (session_id, key)
);

CREATE TABLE IF NOT EXISTS session_v2_instruction_state (
    session_id  TEXT PRIMARY KEY REFERENCES session(id) ON DELETE CASCADE,
    baseline    TEXT NOT NULL,
    observed    TEXT NOT NULL CHECK (json_type(observed) = 'object'),
    epoch_start INTEGER NOT NULL,
    through_seq INTEGER NOT NULL
);
