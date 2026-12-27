-- +goose Up
-- The web queue rows of a session live with the session.
CREATE TABLE web_queue_items (
    id TEXT NOT NULL PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    client_op_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1,
    state TEXT NOT NULL CHECK (state IN ('pending','leased','executing','done','failed','uncertain','canceled')),
    payload_json TEXT NOT NULL,
    op_digest TEXT NOT NULL,
    execution_id TEXT,
    attempt_fence INTEGER,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    last_error TEXT,
    execution_outcome TEXT,
    UNIQUE (session_id, client_op_id),
    UNIQUE (session_id, seq)
);
CREATE INDEX idx_web_queue_items_session_state ON web_queue_items (session_id, state);
CREATE INDEX idx_web_queue_items_execution_id ON web_queue_items (execution_id);

CREATE TABLE web_queue_ops (
    session_id TEXT NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    client_op_id TEXT NOT NULL,
    item_id TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('accepted','dispatched','failed','uncertain','canceled','expired','conflict','quota_limited')),
    op_digest TEXT NOT NULL,
    settled_at INTEGER NOT NULL,
    PRIMARY KEY (session_id, client_op_id)
);
CREATE INDEX idx_web_queue_ops_item_id ON web_queue_ops (item_id);

CREATE TABLE web_queue_blobs (
    id TEXT NOT NULL PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    sha256 TEXT NOT NULL,
    bytes BLOB NOT NULL,
    declared_size INTEGER NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('staged','committed')),
    committed_item_id TEXT,
    UNIQUE (session_id, sha256)
);
CREATE INDEX idx_web_queue_blobs_committed_item_id ON web_queue_blobs (committed_item_id);

-- +goose Down
DROP TABLE web_queue_blobs;
DROP TABLE web_queue_ops;
DROP TABLE web_queue_items;
