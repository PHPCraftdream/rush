-- +goose Up
-- PARK lane (joint plan #263, resume design section 2): additive empty table
-- for durable question-phase delta images. One compact ordered EVENT LEDGER:
-- the primary key IS the full delta identity (root, node, token, seq, kind),
-- and each row carries the derived attempt-image snapshot (phase,
-- question_token, charged, quiesced) committed in the SAME writer
-- transaction as the node projection and the root sequence fence. Rows are
-- append-only: an exact replay of a committed delta is a verified no-op
-- (identical snapshot columns), a differing write under the same identity is
-- a hard conflict. Nothing is updated, deleted or backfilled; terminal leaves
-- therefore retain their last image (in particular a settled R receipt).
-- question text, answer bytes, actor and receipt content are NEVER stored:
-- the payload is identifiers and the phase value only. No step cursor is
-- persisted: engine park deltas carry no history cursor, and adoption
-- restores strictly after cursor 0 until the cursor lane lands its own
-- additive migration (this table is never ALTERed).
--
-- charged/quiesced are the emission-time truth derived in ordered delta
-- order per node: publish arms the unit, acknowledge returns it exactly
-- once, accept/consume (re)charge it, expiry and cancel inherit the current
-- charge (L9 containment hold until a later containment Y row), and
-- start_rejected/settled mirror a confirmed release. Every inserted row must
-- satisfy park.ValidateImage before the write (writer-side, fails closed).
--
-- Retention: the row cascades with its batch_nodes node, so root retention
-- (DeleteBatchSubtree) and session expiry reclaim park history with the
-- tree. No ALTER, rewrite, drop or reinterpretation of historical rows; old
-- rows elsewhere are untouched. The Down section exists per repository
-- convention for a clean teardown of this dormant table only.

CREATE TABLE batch_park_images (
    root_id TEXT NOT NULL,
    node_id TEXT NOT NULL REFERENCES batch_nodes (node_id) ON DELETE CASCADE,
    owner_session_id TEXT NOT NULL,
    logical_token INTEGER NOT NULL CHECK (logical_token > 0),
    question_seq INTEGER NOT NULL CHECK (question_seq > 0),
    kind TEXT NOT NULL CHECK (kind IN (
        'park_published', 'park_acknowledged', 'answer_accepted',
        'answer_consumed', 'question_expired', 'start_rejected',
        'settled', 'cancel', 'expire', 'exit_confirmed')),
    phase TEXT NOT NULL CHECK (phase IN (
        '', 'waiting_for_answer', 'answered', 'resumed',
        'expired', 'cancelled')),
    question_token INTEGER NOT NULL CHECK (question_token > 0),
    charged INTEGER NOT NULL CHECK (charged IN (0, 1)),
    quiesced INTEGER NOT NULL CHECK (quiesced IN (0, 1)),
    projection_sequence INTEGER NOT NULL CHECK (projection_sequence > 0),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (root_id, node_id, logical_token, question_seq, kind),
    CHECK (charged + quiesced <= 1)
);
CREATE INDEX idx_batch_park_images_root_order
    ON batch_park_images (root_id, projection_sequence);
CREATE INDEX idx_batch_park_images_node_order
    ON batch_park_images (node_id, projection_sequence);

-- +goose Down
DROP TABLE IF EXISTS batch_park_images;
