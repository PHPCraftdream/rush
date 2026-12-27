-- Durable data layer of the web server queue (branch 3 of
-- docs/plans/2026-12-26-web-server-queue-plan.md). Every statement runs on
-- the database handle of its session: the shared store or a per-tree
-- database. Tables live in 20261227000001_web_queue.sql; this file adds
-- no schema.

-- name: InsertWebQueueItem :one
-- Admission and retry insert: idempotent on (session_id, client_op_id) --
-- a replay that lost the race gets no row and settles from the receipt.
INSERT INTO web_queue_items (
    id, session_id, client_op_id, seq, state, payload_json, op_digest,
    created_at, updated_at
) VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, ?)
ON CONFLICT (session_id, client_op_id) DO NOTHING
RETURNING *;

-- name: GetWebQueueItem :one
SELECT * FROM web_queue_items
WHERE session_id = ? AND id = ?;

-- name: NextWebQueueItemSeq :one
SELECT CAST(COALESCE(MAX(seq), 0) + 1 AS INTEGER)
FROM web_queue_items
WHERE session_id = ?;

-- name: UpdateWebQueueItemEditCAS :execrows
-- Edit CAS: only a pending row at the expected revision changes (freeze
-- rule, plan 3.3). 0 rows means frozen, stale revision or not found.
UPDATE web_queue_items
SET payload_json = ?, revision = revision + 1, updated_at = ?
WHERE session_id = ? AND id = ? AND revision = ? AND state = 'pending';

-- name: UpdateWebQueueItemRemoveCAS :execrows
-- Remove CAS: a pending, failed or uncertain row may be removed (plan 3.3:
-- failed and uncertain stay actionable; done is terminal). The row is
-- retained as canceled history (plan 1.1); its blobs are collected by the
-- reference-aware sweeper (plan 4.2). 0 rows means frozen, not removable,
-- stale revision or not found.
UPDATE web_queue_items
SET state = 'canceled', revision = revision + 1, updated_at = ?
WHERE session_id = ? AND id = ? AND revision = ? AND state IN ('pending', 'failed', 'uncertain');

-- name: BumpWebQueueItemRetryCAS :execrows
-- Retry CAS on the failed/uncertain source item: only serializes retries
-- (the source keeps its state; the new item carries no old execution
-- identity, plan 3.1).
UPDATE web_queue_items
SET revision = revision + 1, updated_at = ?
WHERE session_id = ? AND id = ? AND revision = ? AND state IN ('failed', 'uncertain');

-- name: PromoteWebQueueItemCAS :execrows
-- Phase P freeze CAS (plan 2.2): one pending row joins the frozen prefix
-- only at its expected revision. 0 rows aborts the whole prefix; the
-- revision bump is what moves the session's queue revision so clients
-- resnapshot and see the frozen state.
UPDATE web_queue_items
SET state = 'leased', execution_id = ?, attempt_fence = ?, revision = revision + 1, updated_at = ?
WHERE session_id = ? AND id = ? AND state = 'pending' AND revision = ?;

-- name: SnapshotVersion :one
-- Consistent-snapshot identity: max_seq is the snapshot epoch (changes
-- only on admission), sum_revision the monotonic per-session revision
-- (every item mutation bumps exactly one row's revision; rows are never
-- deleted before the session cascade).
SELECT CAST(COALESCE(MAX(seq), 0) AS INTEGER) AS max_seq,
       CAST(COALESCE(SUM(revision), 0) AS INTEGER) AS sum_revision
FROM web_queue_items
WHERE session_id = ?;

-- name: ListWebQueueActionablePage :many
-- One actionable (non-done) snapshot page at a stable revision, oldest
-- first; the caller pins (epoch, revision) across pages (plan 4.5).
SELECT * FROM web_queue_items
WHERE session_id = ? AND state != 'done' AND seq > sqlc.arg(after_seq)
ORDER BY seq ASC
LIMIT sqlc.arg(row_limit);

-- name: ListWebQueueDonePage :many
-- One done-history snapshot page, newest first (plan 4.5).
SELECT * FROM web_queue_items
WHERE session_id = ? AND state = 'done' AND seq < sqlc.arg(before_seq)
ORDER BY seq DESC
LIMIT sqlc.arg(row_limit);

-- name: ListWebQueueStateCounts :many
-- Snapshot summary: row counts by state.
SELECT state, COUNT(*) AS n
FROM web_queue_items
WHERE session_id = ?
GROUP BY state;

-- name: CountWebQueuePendingItems :one
SELECT COUNT(*) FROM web_queue_items
WHERE session_id = ? AND state = 'pending';

-- name: CountWebQueueCanceledItems :one
-- Deletion credits: one granted per removed pending item (plan 1.1).
SELECT COUNT(*) FROM web_queue_items
WHERE session_id = ? AND state = 'canceled';

-- name: CountWebQueueMutationReceipts :one
-- Lifetime accepted mutations: only accepted changes persist receipts
-- (plan 1.1), so the receipt count is the accepted-mutation count.
SELECT COUNT(*) FROM web_queue_ops
WHERE session_id = ?;

-- name: CountWebQueueEditRemoveUsage :one
-- Receipts that created no item: edits and removes (enqueue and retry
-- each create exactly one item keyed by the same client_op_id).
SELECT COUNT(*)
FROM web_queue_ops o
WHERE o.session_id = ?
  AND NOT EXISTS (
      SELECT 1 FROM web_queue_items i
      WHERE i.session_id = o.session_id AND i.client_op_id = o.client_op_id
  );

-- name: InsertWebQueueOpReceipt :exec
INSERT INTO web_queue_ops (
    session_id, client_op_id, item_id, outcome, op_digest, settled_at
) VALUES (?, ?, ?, ?, ?, ?);

-- name: GetWebQueueOpReceipt :one
SELECT * FROM web_queue_ops
WHERE session_id = ? AND client_op_id = ?;

-- name: InsertWebQueueBlob :one
-- Staging: deduped on (session_id, sha256); a replayed stage settles on
-- the existing row.
INSERT INTO web_queue_blobs (id, session_id, sha256, bytes, declared_size, state)
VALUES (?, ?, ?, ?, ?, 'staged')
ON CONFLICT (session_id, sha256) DO NOTHING
RETURNING *;

-- name: GetWebQueueBlob :one
SELECT * FROM web_queue_blobs
WHERE session_id = ? AND sha256 = ?;

-- name: CountWebQueueStagedBytes :one
SELECT CAST(COALESCE(SUM(declared_size), 0) AS INTEGER)
FROM web_queue_blobs
WHERE session_id = ? AND state = 'staged';

-- name: CommitWebQueueBlob :execrows
-- Admission commits the referenced staged blob to its item; a blob
-- already committed (same sha256 reused) is left untouched.
UPDATE web_queue_blobs
SET state = 'committed', committed_item_id = ?
WHERE session_id = ? AND sha256 = ? AND state = 'staged';

-- name: DeleteExpiredStagedWebQueueBlobs :execrows
-- Staged expiry: blob ids embed the staging time (wqb + unix millis), so
-- the cutoff is a plain string compare; committed rows never match.
DELETE FROM web_queue_blobs
WHERE session_id = ? AND state = 'staged' AND id < sqlc.arg(expiry_cutoff);

-- name: CollectWebQueueBlobsOfRemovedItems :execrows
-- Reference-aware committed-blob collection (plan 4.2): a committed blob
-- is collected only when its owning item was removed (canceled) and no
-- protection set is every state except canceled: pending through failed
-- and uncertain are live or retryable, and a done row is its own retained
-- receipt. Other canceled rows are removed history like the owner. The
-- quoted-hex probe is safe: descriptor sha256 values
-- are the only 64-hex quoted strings the payload writer produces.
DELETE FROM web_queue_blobs
WHERE web_queue_blobs.session_id = ? AND web_queue_blobs.state = 'committed'
  AND web_queue_blobs.committed_item_id IN (
      SELECT id FROM web_queue_items
      WHERE web_queue_items.session_id = web_queue_blobs.session_id AND web_queue_items.state = 'canceled'
  )
  AND NOT EXISTS (
      SELECT 1 FROM web_queue_items i
      WHERE i.session_id = web_queue_blobs.session_id
        AND i.state != 'canceled'
        AND instr(i.payload_json, '"' || web_queue_blobs.sha256 || '"') > 0
  );

-- name: CheckWebQueueSession :one
-- Session existence for the typed not-found answer (plan 4.5): after the
-- delete cascade every queue read or mutation is refused not_found instead
-- of reading as an empty queue.
SELECT 1 FROM sessions
WHERE id = ?;
