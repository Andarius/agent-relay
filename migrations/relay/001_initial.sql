CREATE TABLE IF NOT EXISTS messages (
    id TEXT PRIMARY KEY,
    direction TEXT NOT NULL CHECK (direction IN ('in', 'out')),
    peer TEXT NOT NULL,
    login TEXT,
    body TEXT NOT NULL,
    created_at TEXT NOT NULL,
    read_at TEXT
);
