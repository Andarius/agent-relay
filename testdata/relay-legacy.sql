CREATE TABLE messages (
    id TEXT PRIMARY KEY,
    direction TEXT NOT NULL CHECK (direction IN ('in', 'out')),
    peer TEXT NOT NULL,
    login TEXT,
    body TEXT NOT NULL,
    created_at TEXT NOT NULL,
    read_at TEXT
);

INSERT INTO messages VALUES ('old', 'in', 'alice', NULL, 'question', '2026-01-01T00:00:00Z', NULL);
