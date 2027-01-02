CREATE TABLE IF NOT EXISTS local_messages (
    id TEXT PRIMARY KEY,
    sender TEXT NOT NULL,
    recipient TEXT NOT NULL,
    body TEXT NOT NULL,
    created_at TEXT NOT NULL,
    read_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_local_messages_inbox
    ON local_messages(recipient, read_at, created_at);

CREATE TABLE IF NOT EXISTS local_sessions (
    name TEXT NOT NULL,
    pid INTEGER NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (name, pid)
);
