CREATE TABLE local_messages (
    id TEXT PRIMARY KEY,
    sender TEXT NOT NULL,
    recipient TEXT NOT NULL,
    body TEXT NOT NULL,
    created_at TEXT NOT NULL,
    read_at TEXT
);

INSERT INTO local_messages VALUES ('old', 'alice', 'bob', 'question', '2026-01-01T00:00:00Z', NULL);
