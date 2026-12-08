-- +goose Up
-- RECEIPTS (#263 row 09, R-D): additive side tables for durable exact-question
-- storage and the writer protocol (P = immutable ask/route, A1 = immutable
-- authorized answer bytes + one consume-work receipt). Dormant storage only:
-- no physical driver, no user-facing mode, and no change to batch_nodes
-- columns. The schema below is the R-D-REQUIRED SUBSET of the resume design
-- (docs/plans/2026-12-07-batch-resume-design.md section 2); the protocol-row
-- (batch_resume_roots) and step (batch_resume_steps) tables and their later
-- lanes are deliberately absent; the route lane is present as the R-D-minimal
-- INITIAL-assignment storage only (no forwarding/escalation state).
--
-- Tables, keys and retention:
--
--   batch_resume_attempts  PK (root_id, node_id, logical_token); FK to
--     batch_nodes(node_id) ON DELETE CASCADE. One row per admitted logical
--     attempt; logical_token is never reused for another attempt of the node.
--     last_question_seq is the monotone ask high-water mark advanced only in
--     the same transaction that inserts the question.
--   batch_questions        PK (root_id, node_id, logical_token, question_seq
--     > 0); composite FK to the attempt row, CASCADE. The ask frame (child,
--     assistant message, tool call, position, text, options, export id, route
--     revision) is IMMUTABLE after P. parent_key is the node's normalized
--     parent identity derived from batch_nodes: the root node's own parent_id
--     is NULL in batch_nodes and parent_key is NOT NULL, so the root uses the
--     EMPTY STRING as the no-parent sentinel — real node IDs are never empty
--     (the v1 CHECKs and the writers enforce nonempty ids), so '' is an
--     unambiguous sentinel (a NULL parent_key would silently disable the
--     SQLite UNIQUE export scope, which never equates NULLs). Uniqueness:
--     UNIQUE (child_session_id, assistant_message_id, tool_call_id) forbids
--     two asks of one call; the partial unique index on (node_id) for phases
--     ('waiting_for_answer','answered') forbids a second unresolved ask per
--     node; the partial unique index on (root_id, parent_key, export_id)
--     binds an export name to exactly one question per (root, parent).
--   batch_question_routes  PK (root_id, node_id, logical_token, question_seq,
--     route_revision > 0); composite FK to batch_questions, CASCADE. Exactly
--     one INITIAL route assignment per question/revision, written in the same
--     transaction as the question: principal_kind (session|token|human), the
--     server-derived principal_id and the route reason are IMMUTABLE — the
--     primary key makes a second row for the same Q/revision impossible.
--     Forwarding, escalation and delivery state are later lanes.
--   batch_answers          PK = the question key; FK to batch_questions,
--     CASCADE. Insert-once: the primary key IS the compare-and-set that
--     elects exactly one accepted payload per question. text is validated
--     nonblank UTF-8 <= 16 KiB in the writer before insert; text_sha256 pins
--     byte equality for replay. consumed_message_id is the unique child
--     tool-result receipt, FK to messages(id) ON DELETE CASCADE: when session
--     history retention removes the message the receipt goes with it. An
--     aborted row keeps accepted bytes and never carries a receipt.
--   batch_resume_events    PK (root_id, revision > 0); FK to
--     batch_nodes(node_id) CASCADE. Ordered durable work: one row per commit
--     point, strictly increasing revision; UNIQUE (root_id, dedupe_key) makes
--     each work item (published ask, accepted answer, consume receipt,
--     expiry/cancel/abort) happen at most once per root.
--
-- Retention and debt: every row cascades to its batch_nodes row, so root
-- retention (DeleteBatchSubtree) and session expiry reclaim question history
-- with the tree. Writers must purge a root's resume rows only after terminal
-- and only when no question is unresolved ('waiting_for_answer' or
-- 'answered') AND no answer row is unconsumed (consumed_message_id IS NULL):
-- an unconsumed answer stays active debt even after its question's phase
-- moves to 'aborted'/'cancelled'/'expired', so the answer-side debt predicate
-- is phase-independent. Each route row cascades with its question. The Down
-- section (DROP TABLE for the additive tables only) exists per repository
-- convention for a clean teardown of these dormant tables; historical rows are never
-- rewritten. Old and PLAN-TX (batch_logic_*) rows are untouched.

CREATE TABLE batch_resume_attempts (
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    owner_session_id TEXT NOT NULL,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    attempt_ordinal INTEGER NOT NULL CHECK (attempt_ordinal > 0),
    bound_child_session_id TEXT NOT NULL DEFAULT '',
    hard_deadline_unix INTEGER,
    last_question_seq INTEGER NOT NULL DEFAULT 0 CHECK (last_question_seq >= 0),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (root_id, node_id, logical_token)
);

CREATE TABLE batch_questions (
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    owner_session_id TEXT NOT NULL,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    question_seq INTEGER NOT NULL CHECK (question_seq > 0),
    child_session_id TEXT NOT NULL,
    parent_key TEXT NOT NULL,
    assistant_message_id TEXT NOT NULL,
    tool_call_id TEXT NOT NULL,
    call_position INTEGER NOT NULL CHECK (call_position >= 0),
    question_text TEXT NOT NULL,
    options_json TEXT NOT NULL DEFAULT '[]',
    export_id TEXT,
    route_revision INTEGER NOT NULL CHECK (route_revision > 0),
    phase TEXT NOT NULL CHECK (phase IN ('waiting_for_answer', 'answered', 'consumed', 'expired', 'cancelled', 'aborted')),
    disposition_reason TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    expires_at INTEGER,
    PRIMARY KEY (root_id, node_id, logical_token, question_seq),
    FOREIGN KEY (root_id, node_id, logical_token)
        REFERENCES batch_resume_attempts (root_id, node_id, logical_token) ON DELETE CASCADE
);
CREATE UNIQUE INDEX idx_batch_questions_call
    ON batch_questions (child_session_id, assistant_message_id, tool_call_id);
CREATE UNIQUE INDEX idx_batch_questions_open
    ON batch_questions (node_id) WHERE phase IN ('waiting_for_answer', 'answered');
CREATE UNIQUE INDEX idx_batch_questions_export
    ON batch_questions (root_id, parent_key, export_id) WHERE export_id IS NOT NULL;
CREATE INDEX idx_batch_questions_open_owner
    ON batch_questions (owner_session_id, expires_at) WHERE phase = 'waiting_for_answer';

CREATE TABLE batch_question_routes (
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    question_seq INTEGER NOT NULL CHECK (question_seq > 0),
    route_revision INTEGER NOT NULL CHECK (route_revision > 0),
    principal_kind TEXT NOT NULL CHECK (principal_kind IN ('session', 'token', 'human')),
    principal_id TEXT NOT NULL,
    route_reason TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (root_id, node_id, logical_token, question_seq, route_revision),
    FOREIGN KEY (root_id, node_id, logical_token, question_seq)
        REFERENCES batch_questions (root_id, node_id, logical_token, question_seq) ON DELETE CASCADE
);

CREATE TABLE batch_answers (
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    question_seq INTEGER NOT NULL CHECK (question_seq > 0),
    answer_text TEXT NOT NULL CHECK (length(answer_text) > 0),
    text_sha256 TEXT NOT NULL CHECK (length(text_sha256) = 64),
    actor_session_id TEXT NOT NULL,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN ('session', 'token', 'human')),
    accepted_revision INTEGER NOT NULL CHECK (accepted_revision > 0),
    accepted_at INTEGER NOT NULL,
    consumed_message_id TEXT REFERENCES messages (id) ON DELETE CASCADE,
    consumed_revision INTEGER CHECK (consumed_revision IS NULL OR consumed_revision > 0),
    PRIMARY KEY (root_id, node_id, logical_token, question_seq),
    FOREIGN KEY (root_id, node_id, logical_token, question_seq)
        REFERENCES batch_questions (root_id, node_id, logical_token, question_seq) ON DELETE CASCADE,
    CHECK ((consumed_message_id IS NULL) OR (consumed_revision IS NOT NULL)),
    UNIQUE (consumed_message_id)
);

CREATE TABLE batch_resume_events (
    root_id TEXT NOT NULL REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    owner_session_id TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    kind TEXT NOT NULL CHECK (kind IN ('question_published', 'answer_accepted', 'answer_consumed', 'question_expired', 'question_cancelled', 'answer_aborted')),
    question_ref TEXT NOT NULL DEFAULT '',
    dedupe_key TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (root_id, revision),
    UNIQUE (root_id, dedupe_key)
);
CREATE INDEX idx_batch_resume_events_root_time
    ON batch_resume_events (root_id, created_at);

-- +goose Down
DROP TABLE IF EXISTS batch_resume_events;
DROP TABLE IF EXISTS batch_question_routes;
DROP TABLE IF EXISTS batch_answers;
DROP TABLE IF EXISTS batch_questions;
DROP TABLE IF EXISTS batch_resume_attempts;
