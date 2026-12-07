CREATE TABLE IF NOT EXISTS db_snapshots (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    stack              TEXT NOT NULL,
    volume             TEXT NOT NULL,
    source_container   TEXT NOT NULL,
    file_path          TEXT NOT NULL,
    size_bytes         INTEGER NOT NULL DEFAULT 0,
    checksum_sha256    TEXT NOT NULL DEFAULT '',
    app_container      TEXT NOT NULL DEFAULT '',
    app_image_digest   TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL CHECK (status IN ('created', 'failed')),
    error              TEXT NOT NULL DEFAULT '',
    created_at         TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_db_snapshots_stack_created_at
    ON db_snapshots(stack, created_at DESC);
