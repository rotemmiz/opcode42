CREATE TABLE IF NOT EXISTS v2_mcp_skill_cache (
    cache_key TEXT PRIMARY KEY,
    saved_at  INTEGER NOT NULL,
    entries   TEXT NOT NULL CHECK (json_valid(entries) AND json_type(entries) = 'array')
);
