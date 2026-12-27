-- Phase E execution queries (branch 5 of
-- docs/plans/2026-12-26-web-server-queue-plan.md). Same handle rule as
-- web_queue.sql: every statement runs on the database handle of its
-- session. Tables live in 20261227000001_web_queue.sql.

-- name: MarkWebQueueExecutionStarted :execrows
-- Phase E possibly-started marker (plan 2.2): the whole execution flips
-- leased -> executing guarded on the attempt fence. 0 rows means the lease
-- was superseded (execution must not start; plan 3.1 fresh identity rule).
UPDATE web_queue_items
SET state = 'executing', revision = revision + 1, updated_at = ?
WHERE session_id = ? AND execution_id = ? AND attempt_fence = ? AND state = 'leased';

-- name: SettleWebQueueExecution :execrows
-- Persisted execution_outcome (plan 2.2/3.2): independent of the generic
-- pump ack -- the pump row may already be gone. Only rows past the marker
-- (executing) settle; a leased row stays retryable under the pump.
UPDATE web_queue_items
SET state = sqlc.arg(outcome_state), execution_outcome = sqlc.arg(outcome),
    revision = revision + 1, last_error = sqlc.arg(last_error),
    updated_at = sqlc.arg(updated_at)
WHERE session_id = sqlc.arg(session_id) AND execution_id = sqlc.arg(execution_id)
  AND state = 'executing';

-- name: UpdateWebQueueOpsOutcomeForExecution :execrows
-- Durable receipt update (plan 1.1/2.2): a settled execution's accepted
-- receipts project the terminal outcome (failed/uncertain) so a replayed
-- op or a queue_status read settles from the durable receipt, never from
-- a stale accepted row. Only accepted receipts move: a canceled receipt
-- is removed history and is never rewritten. A done execution keeps its
-- accepted receipts (the caller passes no outcome for done).
UPDATE web_queue_ops
SET outcome = sqlc.arg(outcome), settled_at = sqlc.arg(settled_at)
WHERE outcome = 'accepted'
  AND item_id IN (
      SELECT id FROM web_queue_items
      WHERE web_queue_items.session_id = web_queue_ops.session_id
        AND web_queue_items.execution_id = sqlc.arg(execution_id)
  );

-- name: FailWebQueueExecutionPreMarker :execrows
-- Known pre-marker terminal failure (plan 3.1: attachment materialization
-- failure settles the items failed without a possibly-started marker),
-- guarded on the attempt fence: 0 rows means a racing unfreeze or another
-- owner moved the rows first and this caller changes nothing.
UPDATE web_queue_items
SET state = 'failed', execution_outcome = 'failed', last_error = sqlc.arg(last_error),
    revision = revision + 1, updated_at = sqlc.arg(updated_at)
WHERE session_id = sqlc.arg(session_id) AND execution_id = sqlc.arg(execution_id)
  AND attempt_fence = sqlc.arg(attempt_fence) AND state = 'leased';

-- name: UnfreezeWebQueueExecution :execrows
-- Pre-marker unfreeze (plan 3.3): lease expiry / executor crash before
-- Phase E invalidates the stale lease and its fence together; rows return
-- to pending, the old execution id retires, receipts are preserved.
UPDATE web_queue_items
SET state = 'pending', execution_id = NULL, attempt_fence = NULL,
    revision = revision + 1, updated_at = ?
WHERE session_id = ? AND execution_id = ? AND attempt_fence = ? AND state = 'leased';

-- name: ListWebQueueExecutionItems :many
-- The frozen item set of one execution, dispatch order (plan 4.4).
SELECT * FROM web_queue_items
WHERE session_id = ? AND execution_id = ?
ORDER BY seq ASC;

-- name: ListWebQueueUnfinishedItems :many
-- Restart reconciliation input (plan 3.2): every leased (promoted, phase P)
-- or executing (post-marker, phase E) row of one database.
SELECT * FROM web_queue_items
WHERE state IN ('leased', 'executing')
ORDER BY session_id ASC, seq ASC;

-- name: ListWebQueueUnfinishedSessions :many
-- Owned-session reconciliation scan (plan 3.2): candidates per database;
-- the caller filters by the workspace ownership predicate (plan 2.2/4.6).
SELECT DISTINCT session_id FROM web_queue_items
WHERE state IN ('leased', 'executing');

-- name: KnownWebQueueExecution :many
-- Post-restart web-execution recognition: a pump row id equals the
-- execution id of its items, so one probe row proves the row is a web
-- execution (plan 2.2: web-marked rows only).
SELECT id FROM web_queue_items
WHERE session_id = ? AND execution_id = ?
LIMIT 1;
