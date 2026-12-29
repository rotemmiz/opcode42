CREATE TABLE IF NOT EXISTS push_v2 (
    kind TEXT NOT NULL,
    id   TEXT NOT NULL,
    body TEXT NOT NULL CHECK (json_valid(body)),
    PRIMARY KEY (kind, id)
);
