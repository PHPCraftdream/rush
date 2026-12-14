-- +goose Up
-- EFFECT (#263 row 16, resume design section 2, operator answer Q4): additive
-- empty tables for the durable operation ledger and the parent-call ->
-- child-session delegation join. Dormant storage only: no routing, no
-- authorization, no host adoption, no user-facing mode and no change to
-- batch_nodes. Nothing is backfilled, no historical row is rewritten and no
-- existing CHECK is altered.
--
--   batch_effect_operations  PK (root_id, node_id, logical_token,
--     step_ordinal > 0, operation_ordinal > 0); node FK CASCADE. One row per
--     external operation: canonical plan digest, input digest, the registered
--     adapter name/version, the stable idempotency key and the state machine
--     prepared -> dispatched -> recorded | unknown. result_json holds the
--     exact jobbatch.Result persisted BEFORE it is projected; updated_at is
--     the commit time supplied by the writer (never now() inside SQL).
--   batch_effect_decisions  PK = the SAME operation identity: the primary key
--     IS the dedupe, so at most ONE durable effect_unknown recovery-decision
--     identity exists per operation. The row is insert-only; its disposition
--     routing belongs to #291/#292.
--   batch_delegation_joins  PK (owner_session_id, assistant_message_id,
--     tool_call_id, call_position): one row per parent call placement. A
--     distinct assistant message or position reusing the same provider call
--     id is a separate join; the first committed message never absorbs a
--     later generation. Holds BOTH ends plus the parent history cursor and
--     the single result-delivery receipt (message id + revision). The partial
--     unique index on the receipt message makes one delivered result serve at
--     most one join, so a nested join is delivered exactly once.
--
-- Retention: every row cascades with its batch_nodes row, so root retention
-- (DeleteBatchSubtree) and session expiry reclaim the ledger and the joins
-- with the tree. This migration is additive only: it contains no down
-- section, no backfill and no rewrite of an existing CHECK.

CREATE TABLE batch_effect_operations (
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    owner_session_id TEXT NOT NULL,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    step_ordinal INTEGER NOT NULL CHECK (step_ordinal > 0),
    operation_ordinal INTEGER NOT NULL CHECK (operation_ordinal > 0),
    plan_digest TEXT NOT NULL CHECK (length(plan_digest) = 64),
    input_digest TEXT NOT NULL CHECK (length(input_digest) = 64),
    adapter_name TEXT NOT NULL CHECK (length(adapter_name) > 0),
    adapter_version TEXT NOT NULL CHECK (length(adapter_version) > 0),
    idempotency_key TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('prepared', 'dispatched', 'recorded', 'unknown')),
    retry_count INTEGER NOT NULL DEFAULT 0 CHECK (retry_count >= 0),
    result_json TEXT,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (
        root_id, node_id, logical_token, step_ordinal, operation_ordinal
    ),
    CHECK ((state = 'recorded') OR (result_json IS NULL))
);
CREATE INDEX idx_batch_effect_operations_owner
    ON batch_effect_operations (owner_session_id, state);

CREATE TABLE batch_effect_decisions (
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    step_ordinal INTEGER NOT NULL CHECK (step_ordinal > 0),
    operation_ordinal INTEGER NOT NULL CHECK (operation_ordinal > 0),
    decision_id TEXT NOT NULL,
    decision_kind TEXT NOT NULL CHECK (decision_kind = 'effect_unknown'),
    adapter_name TEXT NOT NULL,
    adapter_version TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (
        root_id, node_id, logical_token, step_ordinal, operation_ordinal
    ),
    FOREIGN KEY (
        root_id, node_id, logical_token, step_ordinal, operation_ordinal
    ) REFERENCES batch_effect_operations (
        root_id, node_id, logical_token, step_ordinal, operation_ordinal
    ) ON DELETE CASCADE,
    UNIQUE (decision_id)
);

CREATE TABLE batch_delegation_joins (
    owner_session_id TEXT NOT NULL,
    assistant_message_id TEXT NOT NULL,
    tool_call_id TEXT NOT NULL,
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    call_position INTEGER NOT NULL CHECK (call_position >= 0),
    child_session_id TEXT NOT NULL CHECK (length(child_session_id) > 0),
    child_root_id TEXT NOT NULL DEFAULT '',
    history_cursor INTEGER NOT NULL CHECK (history_cursor >= 0),
    delivery_receipt_message_id TEXT REFERENCES messages (id) ON DELETE CASCADE,
    delivery_revision INTEGER CHECK (delivery_revision IS NULL OR delivery_revision > 0),
    receipt_assistant_message_id TEXT,
    receipt_tool_call_id TEXT,
    receipt_call_position INTEGER CHECK (receipt_call_position IS NULL OR receipt_call_position >= 0),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (owner_session_id, assistant_message_id, tool_call_id, call_position),
    CHECK (
        (delivery_receipt_message_id IS NULL AND receipt_assistant_message_id IS NULL AND receipt_tool_call_id IS NULL AND receipt_call_position IS NULL)
        OR (delivery_receipt_message_id IS NOT NULL AND delivery_revision IS NOT NULL AND receipt_assistant_message_id IS NOT NULL AND receipt_tool_call_id IS NOT NULL AND receipt_call_position IS NOT NULL)
    )
);
CREATE UNIQUE INDEX idx_batch_delegation_joins_receipt
    ON batch_delegation_joins (delivery_receipt_message_id)
    WHERE delivery_receipt_message_id IS NOT NULL;
CREATE INDEX idx_batch_delegation_joins_child
    ON batch_delegation_joins (child_session_id);
CREATE INDEX idx_batch_delegation_joins_message
    ON batch_delegation_joins (assistant_message_id);

-- One whole-step plan identity per attempted generation: the ordered
-- positions, full plan and admitted budget. Insert-once; a replay compares.
CREATE TABLE batch_effect_steps (
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    owner_session_id TEXT NOT NULL,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    step_ordinal INTEGER NOT NULL CHECK (step_ordinal > 0),
    plan_digest TEXT NOT NULL CHECK (length(plan_digest) = 64),
    budget INTEGER NOT NULL CHECK (budget >= 0),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (root_id, node_id, logical_token, step_ordinal)
);
