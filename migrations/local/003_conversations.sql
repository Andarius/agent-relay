CREATE TABLE IF NOT EXISTS local_conversations (
    id TEXT PRIMARY KEY,
    proc TEXT NOT NULL,
    name TEXT NOT NULL,
    cwd TEXT NOT NULL,
    seen_at INTEGER NOT NULL
);
