-- +goose Up
-- PLAN-TX (#263 row 08, P1c): additive side tables for batch logic (P1b
-- decision definitions, closed decisions and the exact Add creation delta).
-- The tables are written and read only by the batch projection transactions
-- (sessionbatch BatchStore) in the same writer transaction as the node rows,
-- notices and runner checkpoint, so no logic row, delta entry or decision
-- can survive a failed or rejected commit. Legacy batches never touch them:
-- with no definitions in a transition, nothing is written and nothing is
-- read back, and pre-existing batch_nodes rows are preserved untouched.
--
-- The only foreign keys point at batch_nodes.node_id (globally unique,
-- engine-derived ordinal paths) with ON DELETE CASCADE, so retention's
-- DeleteBatchSubtree and the rerun void path reclaim logic rows together
-- with their tree. There is no resume-schema dependency of any kind here.

CREATE TABLE batch_logic_definitions (
    node_id TEXT PRIMARY KEY REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    root_id TEXT NOT NULL,
    owner_session_id TEXT NOT NULL,
    item_name TEXT NOT NULL DEFAULT '',
    needs_json TEXT NOT NULL,
    if_source TEXT,
    definition_version INTEGER NOT NULL DEFAULT 1 CHECK (definition_version >= 1)
);
CREATE INDEX idx_batch_logic_definitions_root
    ON batch_logic_definitions (owner_session_id, root_id);

CREATE TABLE batch_logic_decisions (
    node_id TEXT PRIMARY KEY REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    root_id TEXT NOT NULL,
    owner_session_id TEXT NOT NULL,
    outcome_state TEXT NOT NULL CHECK (outcome_state IN ('skipped', 'failed')),
    reason TEXT NOT NULL,
    decision_sequence INTEGER NOT NULL CHECK (decision_sequence > 0)
);
CREATE INDEX idx_batch_logic_decisions_root
    ON batch_logic_decisions (owner_session_id, root_id);

CREATE TABLE batch_logic_add_delta (
    root_id TEXT NOT NULL REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    owner_session_id TEXT NOT NULL,
    sequence INTEGER NOT NULL CHECK (sequence > 0),
    node_id TEXT NOT NULL REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    PRIMARY KEY (root_id, sequence, node_id)
);
CREATE INDEX idx_batch_logic_add_delta_root
    ON batch_logic_add_delta (owner_session_id, root_id);

-- +goose Down
DROP TABLE IF EXISTS batch_logic_add_delta;
DROP TABLE IF EXISTS batch_logic_decisions;
DROP TABLE IF EXISTS batch_logic_definitions;
