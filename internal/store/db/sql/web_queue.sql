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
-- Occupied pending slots (plan 4.1): pending rows, rows an interrupt or
-- inject holds reserved (fence 0, they return on expiry), and a draft-only
-- intent (interrupt or inject marker), which counts once: an interrupt
-- intent becomes pending on confirm, an inject intent is consumed by the
-- live turn (its slot frees on consume, conservatively held until then).
SELECT COUNT(*) FROM web_queue_items AS i
WHERE i.session_id = ? AND (i.state = 'pending'
    OR (i.state = 'leased' AND i.attempt_fence = 0)
    OR (i.state = 'leased' AND i.execution_id IS NULL
        AND (json_extract(i.payload_json, '$.webQueueInterrupt') IS NOT NULL
            OR json_extract(i.payload_json, '$.webQueueInject') IS NOT NULL)
        AND NOT EXISTS (SELECT 1 FROM web_queue_items AS r
            WHERE r.session_id = i.session_id AND r.execution_id = i.id
                AND r.state = 'leased')));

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

-- ---- Branch 6 (plan 2.3b): durable priority interrupt intents -------------
-- The intent row IS the aggregate web_queue_items row: it is inserted
-- directly into the nonrunnable 'leased' hold (no dispatcher ever promotes
-- a leased row), carrying the plan-2.3a opaque target token in a dedicated
-- payload marker (webQueueInterrupt). The referenced items are reserved in
-- the SAME transaction via the same pending -> leased freeze CAS as Phase P
-- (plan 2.2), their reservation identity being the intent row's id with
-- attempt_fence 0 -- a reservation, never a promoted execution (no pump
-- row is ever written for it). Only a CONFIRMED exact-token cancel makes
-- the intent runnable; every other path releases or settles without ever
-- auto-running it (plan 2.3b step 3).

-- name: ConfirmWebQueueInterruptIntent :execrows
-- Only a confirmed exact-token cancel runs the priority job (plan 2.3b
-- step 2): the intent leaves the nonrunnable hold as ordinary pending
-- work (the dispatcher's next admission), its payload rewritten WITHOUT
-- the intent marker so the promoted content is exactly the user's fold.
UPDATE web_queue_items
SET state = 'pending', payload_json = ?, revision = revision + 1,
    updated_at = ?
WHERE session_id = ? AND id = ? AND state = 'leased';

-- name: CancelWebQueueInterruptIntent :execrows
-- Expired / reconciled intent: it never auto-runs (plan 2.3b step 3), so
-- it leaves the hold as canceled history carrying the typed reason.
UPDATE web_queue_items
SET state = 'canceled', last_error = ?, revision = revision + 1,
    updated_at = ?
WHERE session_id = ? AND id = ? AND state = 'leased';

-- name: FoldWebQueueReservedItems :execrows
-- Confirmed cancel: the reserved refs take the DECLARED canceled state
-- (plan 1.1 -- no new state is introduced) and their reservation identity
-- retires with the confirmation (plan 3.1: a stale reservation can never
-- re-enter a later execution).
UPDATE web_queue_items
SET state = 'canceled', execution_id = NULL, attempt_fence = NULL,
    revision = revision + 1, updated_at = ?
WHERE session_id = ? AND execution_id = ? AND attempt_fence = ?
  AND state = 'leased';

-- name: FailWebQueueReservedItems :execrows
-- Signal-window crash reconciliation (plan 2.3b step 3): the cancel
-- outcome is unknown, so the reserved items settle uncertain -- never
-- auto-run, never auto-retried; only queue_retry (a fresh identity) may
-- act on them.
UPDATE web_queue_items
SET state = 'uncertain', execution_outcome = 'uncertain', last_error = ?,
    execution_id = NULL, attempt_fence = NULL, revision = revision + 1,
    updated_at = ?
WHERE session_id = ? AND execution_id = ? AND attempt_fence = ?
  AND state = 'leased';

-- name: ListWebQueueAbandonedIntents :many
-- Candidates for the signal-window reconciliation (plan 2.3b step 3):
-- leased intent rows whose reservation deadline (their untouched
-- updated_at, armed at insert and re-armed by every live claim) has
-- passed -- i.e. intents no live sender can still be signaling. The read
-- is advisory; the reconciliation claim itself is the guarded
-- AbandonWebQueueInterruptIntent write inside its own transaction.
SELECT * FROM web_queue_items
WHERE session_id = ? AND state = 'leased' AND execution_id IS NULL
  AND attempt_fence IS NULL
  AND json_extract(payload_json, '$.webQueueInterrupt') IS NOT NULL
  AND updated_at <= sqlc.arg(deadline);

-- name: ClaimWebQueueInterruptIntent :execrows
-- The sender's claim BEFORE its cancel callback (plan 2.3b step 2): one
-- guarded write re-arms the reservation deadline and bumps the revision,
-- so a concurrent cross-process reconciler (whose claim predicate reads
-- the same row under the single writer) can neither claim nor abandon the
-- intent while the signal settles. 0 rows = the intent is already gone.
UPDATE web_queue_items
SET updated_at = ?
WHERE session_id = ? AND id = ?
  AND state = 'leased' AND execution_id IS NULL AND attempt_fence IS NULL
  AND json_extract(payload_json, '$.webQueueInterrupt') IS NOT NULL;

-- name: AbandonWebQueueInterruptIntent :execrows
-- The reconciler's claim (plan 2.3b step 3): a guarded write that wins
-- ONLY against an expired, unconfirmed, unpromoted intent (exact marker
-- field, NULL execution identity, deadline passed). The aggregate becomes
-- a retryable UNCERTAIN item -- the interrupt marker is stripped from its
-- payload (queue_retry copies payload_json verbatim) while the draft text
-- and attachment descriptors stay, keeping their committed blobs alive
-- through GC. 0 rows = a live sender claimed/confirmed/expired first.
UPDATE web_queue_items
SET state = 'uncertain', execution_outcome = 'uncertain', last_error = ?,
    payload_json = ?, revision = revision + 1, updated_at = ?
WHERE session_id = ? AND id = ?
  AND state = 'leased' AND execution_id IS NULL AND attempt_fence IS NULL
  AND json_extract(payload_json, '$.webQueueInterrupt') IS NOT NULL
  AND updated_at <= sqlc.arg(deadline);

-- name: SetWebQueueOpsOutcomeForItem :execrows
-- Receipt projection by item (plan 1.1): an interrupt receipt settles
-- from accepted to its confirmed (dispatched) / expired / uncertain
-- outcome. Only accepted receipts move -- a settled receipt is never
-- rewritten.
UPDATE web_queue_ops
SET outcome = ?, settled_at = ?
WHERE session_id = ? AND item_id = ? AND outcome = 'accepted';

-- name: ListWebQueuePriorityItem :many
-- Branch 6 (plan 2.3b step 4): the oldest CONFIRMED priority intent --
-- marked durably in its payload (exact JSON field, never a substring
-- of user content) so the priority survives restarts -- is admitted
-- ALONE, ahead of any normal pending prefix.
SELECT * FROM web_queue_items
WHERE session_id = ? AND state = 'pending'
  AND json_extract(payload_json, '$.webQueuePriority') = 1
ORDER BY seq ASC
LIMIT 1;

-- ---- Branch 7 (plan 2.3b): durable inject intents --------------------------
-- The inject intent row IS the reserved aggregate web_queue_items row,
-- inserted directly into the nonrunnable 'leased' hold (exactly the
-- interrupt intent shape, but with the webQueueInject payload marker). The
-- referenced items are reserved in the SAME transaction via the same
-- pending -> leased freeze CAS as Phase P (plan 2.2), their reservation
-- identity being the intent row's id with attempt_fence 0. There is NO
-- signal: the real consumer's PrepareStep for the exact generation token
-- transactionally consumes the intent (guarded write below) and folds the
-- reserved refs; every non-consumed release restores the refs and drops the
-- reservation (plan 2.3b step 1/3).

-- name: ListWebQueuePendingInjectIntents :many
-- Unconsumed inject intents of one session, oldest first: the drain reads
-- them per PrepareStep; the exact-generation fence is decided by the caller
-- against the issued token, never here.
SELECT * FROM web_queue_items
WHERE session_id = ? AND state = 'leased' AND execution_id IS NULL
  AND attempt_fence IS NULL
  AND json_extract(payload_json, '$.webQueueInject') IS NOT NULL
ORDER BY seq ASC;

-- name: ConsumeWebQueueInjectIntent :execrows
-- The fenced consume (plan 2.3b step 2): the intent takes the
-- possibly-started EXECUTING marker in the same transaction as the
-- transcript row insert. The payload (and its webQueueInject marker) is
-- left UNTOUCHED here: the executing intent is still ambiguous (the model
-- may or may not have been sent the spliced message), and reconciliation
-- needs the marker's token to classify it (plan 2.3b step 3/4). Only
-- ConfirmInject -- after the message was actually sent -- settles it done
-- and strips the marker. 0 rows = the intent was already consumed or
-- released: never consume twice.
UPDATE web_queue_items
SET state = 'executing', execution_outcome = 'executing',
    revision = revision + 1, updated_at = ?
WHERE session_id = ? AND id = ?
  AND state = 'leased' AND execution_id IS NULL AND attempt_fence IS NULL
  AND json_extract(payload_json, '$.webQueueInject') IS NOT NULL;

-- name: ConfirmWebQueueInjectIntent :execrows
-- The post-send confirmation (plan 2.3b step 2 tail): the executing inject
-- intent settles done WITH its execution outcome and its payload rewritten
-- WITHOUT the intent marker (history hygiene). 0 rows = the intent is not
-- an executing inject intent anymore (already confirmed, or reconciled
-- uncertain): never settle dispatch twice.
UPDATE web_queue_items
SET state = 'done', execution_outcome = 'done', payload_json = ?,
    revision = revision + 1, updated_at = ?
WHERE session_id = ? AND id = ?
  AND state = 'executing' AND execution_outcome = 'executing'
  AND execution_id IS NULL AND attempt_fence IS NULL
  AND json_extract(payload_json, '$.webQueueInject') IS NOT NULL;

-- name: ReleaseWebQueueInjectIntent :execrows
-- A non-consumed release (plan 2.3b step 1/3: expired, generation gone):
-- the intent leaves the hold as canceled history carrying the typed reason;
-- the draft text and attachment descriptors stay in its payload, so the
-- retained draft stays recoverable. 0 rows = already consumed or released.
UPDATE web_queue_items
SET state = 'canceled', last_error = ?, payload_json = ?, revision = revision + 1,
    updated_at = ?
WHERE session_id = ? AND id = ?
  AND state = 'leased' AND execution_id IS NULL AND attempt_fence IS NULL
  AND json_extract(payload_json, '$.webQueueInject') IS NOT NULL;

-- name: ListWebQueueInjectIntents :many
-- Candidates for the inject reconciliation (plan 2.3b step 3/4): every
-- unconsumed inject intent -- leased (never consumed) or executing
-- (consumed, awaiting its post-send confirmation). There is NO deadline:
-- liveness is decided per intent by the caller's RAM token predicate
-- (live func), never by a clock. The read is advisory; the guarded write
-- decides.
SELECT * FROM web_queue_items
WHERE session_id = ? AND execution_id IS NULL AND attempt_fence IS NULL
  AND state IN ('leased', 'executing')
  AND json_extract(payload_json, '$.webQueueInject') IS NOT NULL
ORDER BY seq ASC;

-- name: UncertainWebQueueInjectIntent :execrows
-- The executing-intent abandonment (plan 2.3b step 4): the token is no
-- longer live, so the post-send confirmation can never arrive -- the send
-- outcome is unknown: the intent settles UNCERTAIN with the marker
-- stripped (draft text and attachment descriptors retained for
-- queue_retry), it never auto-replays. 0 rows = a racing confirm or a
-- live drain already moved it.
UPDATE web_queue_items
SET state = 'uncertain', execution_outcome = 'uncertain', last_error = ?,
    payload_json = ?, revision = revision + 1, updated_at = ?
WHERE session_id = ? AND id = ?
  AND state = 'executing' AND execution_outcome = 'executing'
  AND execution_id IS NULL AND attempt_fence IS NULL
  AND json_extract(payload_json, '$.webQueueInject') IS NOT NULL;

-- name: SetWebQueueOpsOutcomeForInjectItem :execrows
-- Receipt projection for ONE inject intent by id (plan 1.1): accepted moves
-- to its consumed (dispatched) or released (expired) outcome. Only accepted
-- receipts move -- a settled receipt is never rewritten.
UPDATE web_queue_ops
SET outcome = ?, settled_at = ?
WHERE session_id = ? AND item_id = ? AND outcome = 'accepted';

-- Preserve only a claimed execution; a promoted pending row never started.
-- name: MarkWebQueueStoppedExecutions :execrows
UPDATE web_queue_items
SET state = 'executing',
    revision = revision + 1, updated_at = ?
WHERE web_queue_items.session_id = ? AND web_queue_items.state = 'leased'
  AND web_queue_items.execution_id IS NOT NULL AND web_queue_items.attempt_fence IS NOT NULL AND web_queue_items.attempt_fence != 0
  AND EXISTS (
      SELECT 1 FROM session_run_queue r
      WHERE r.session_id = web_queue_items.session_id
        AND r.id = web_queue_items.execution_id
        AND r.status = 'leased'
  );

-- An unconsumed inject and an unconfirmed interrupt never ran; canceled, neither
-- can be confirmed or released to pending by a sender that settles it later.
-- Their held refs go first, while the intent still names them.
-- name: CancelWebQueueStoppedIntentRefs :execrows
UPDATE web_queue_items
SET state = 'canceled', execution_id = NULL, attempt_fence = NULL,
    last_error = 'session_stopped', revision = revision + 1, updated_at = ?
WHERE web_queue_items.session_id = ? AND web_queue_items.state = 'leased' AND web_queue_items.attempt_fence = 0
  AND EXISTS (
      SELECT 1 FROM web_queue_items intent
      WHERE intent.session_id = web_queue_items.session_id
        AND intent.id = web_queue_items.execution_id
        AND intent.state = 'leased' AND intent.execution_id IS NULL
        AND intent.attempt_fence IS NULL
        AND (json_extract(intent.payload_json, '$.webQueueInject') IS NOT NULL
          OR json_extract(intent.payload_json, '$.webQueueInterrupt') IS NOT NULL)
  );

-- name: CancelWebQueueStoppedIntents :execrows
UPDATE web_queue_items
SET state = 'canceled', last_error = 'session_stopped',
    revision = revision + 1, updated_at = ?
WHERE web_queue_items.session_id = ? AND web_queue_items.state = 'leased'
  AND web_queue_items.execution_id IS NULL AND web_queue_items.attempt_fence IS NULL
  AND (json_extract(payload_json, '$.webQueueInject') IS NOT NULL
    OR json_extract(payload_json, '$.webQueueInterrupt') IS NOT NULL);

-- Pending work (including confirmed priority interrupts) never ran.
-- name: CancelWebQueueStoppedPendingItems :execrows
UPDATE web_queue_items
SET state = 'canceled', last_error = 'session_stopped',
    revision = revision + 1, updated_at = ?
WHERE web_queue_items.session_id = ? AND web_queue_items.state = 'pending';

-- Any other lease without a matching claimed pump row never started.
-- name: CancelWebQueueStoppedLeasedItems :execrows
UPDATE web_queue_items
SET state = 'canceled', last_error = 'session_stopped',
    revision = revision + 1, updated_at = ?
WHERE web_queue_items.session_id = ? AND web_queue_items.state = 'leased'
  AND (web_queue_items.attempt_fence IS NULL OR web_queue_items.attempt_fence != 0)
  AND json_extract(payload_json, '$.webQueueInterrupt') IS NULL
  AND json_extract(payload_json, '$.webQueueInject') IS NULL
  AND NOT (
      execution_id IS NOT NULL AND attempt_fence IS NOT NULL
      AND EXISTS (
          SELECT 1 FROM session_run_queue r
          WHERE r.session_id = web_queue_items.session_id
            AND r.id = web_queue_items.execution_id
            AND r.status = 'leased'
      )
  );

-- name: SetWebQueueStoppedReceipts :execrows
UPDATE web_queue_ops
SET outcome = 'canceled', settled_at = ?
WHERE web_queue_ops.session_id = ? AND web_queue_ops.outcome = 'accepted'
  AND EXISTS (
      SELECT 1 FROM web_queue_items i
      WHERE i.session_id = web_queue_ops.session_id
        AND i.id = web_queue_ops.item_id
        AND i.state = 'canceled' AND i.last_error = 'session_stopped'
  );
