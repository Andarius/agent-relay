CREATE TABLE IF NOT EXISTS local_requests (
    request_id TEXT PRIMARY KEY,
    asker TEXT NOT NULL,
    claimed_by TEXT,
    claim_until REAL,
    attempt INTEGER NOT NULL DEFAULT 0,
    reply_id TEXT UNIQUE
);

CREATE INDEX IF NOT EXISTS idx_local_requests_open
    ON local_requests(asker) WHERE reply_id IS NULL;
