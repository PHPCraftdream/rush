// Branch 6 durable priority interrupt intent (plan 2.3b of
// docs/plans/2026-12-26-web-server-queue-plan.md). A web interrupt never
// writes a mailbox Replacement. Flow:
//
//  1. Interrupt commits the reservation (Phase P-shaped freeze CAS on the
//     refs) and the durable nonrunnable intent row — opaque token only,
//     receipt accepted — in its OWN transaction. The deadline anchor is
//     the row's untouched updated_at (armed at insert, never a clock-
//     derived attempt fence; reservations keep fence 0).
//  2. ClaimInterrupt opens the settlement transaction and CLAIMS the
//     intent with a guarded write BEFORE the caller signals the executor;
//     the writer stays held through signal and settlement. A reconciler
//     in any process therefore can neither claim nor abandon a claimed
//     intent, and a delayed sender (claim lost) never signals. The
//     callback itself does no DB IO — nothing under the mailbox lock.
//  3. Confirmed cancel: pending with the durable webQueuePriority marker
//     (oldest-priority-alone admission), refs canceled, receipt
//     dispatched. Stale: refs restored, receipt expired{generation_gone}.
//  4. Abandoned (deadline passed, no claim): the aggregate becomes a
//     retryable UNCERTAIN item — marker stripped, draft text/attachments
//     (and their committed blobs) retained — refs uncertain, receipt
//     uncertain; it never auto-runs.
package queueplan

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/PHPCraftdream/rush/internal/store/db"
)

// InterruptIntent is the plan-2.3b payload marker: the opaque wire token
// (plan 2.3a) only — the RAM Call pointer never leaves the executor.
type InterruptIntent struct {
	TargetToken string `json:"targetToken"`
}

// ReasonGenerationGone is the typed expired reason (plan 2.3a: a
// generation deterministically stale before the signal window).
const ReasonGenerationGone = "generation_gone"

// reasonInterruptUnknown is the abandonment reason: the cancel outcome is
// unknown, the aggregate is retryable-uncertain, it never auto-runs.
const reasonInterruptUnknown = "interrupt_outcome_unknown"

// intentReservationGraceSeconds is the durable reservation grace: an
// unconfirmed intent whose updated_at (armed at insert, re-armed by every
// live claim) is older than this is abandoned by reconciliation. Long
// enough for any real signal window, short enough to bound a crash's
// ambiguity; tests drive the clock, never sleeps.
const intentReservationGraceSeconds = int64(30)

// interruptIntentFence is the reservation fence of the reserved refs: NOT
// a promoted execution fence (no pump row exists for a reservation), so
// fence zero keeps every execution-fence query missing them and the
// generic plan-3.2 Reconcile skips them (only ReconcileIntents moves
// them).
const interruptIntentFence = int64(0)

// intentReserveInsert writes the nonrunnable intent row (shared with the
// branch-7 inject intent, inject.go: same hold shape, different payload
// marker). Raw SQL
// mirrors web_queue.sql's InsertWebQueueItem with the hold state born
// leased and no execution identity (pattern precedent: the pump-row
// delete in execution.go Reconcile).
const intentReserveInsert = `INSERT INTO web_queue_items (
    id, session_id, client_op_id, seq, state, payload_json, op_digest,
    created_at, updated_at
) VALUES (?, ?, ?, ?, 'leased', ?, ?, ?, ?)
ON CONFLICT (session_id, client_op_id) DO NOTHING;`

// Interrupt records the durable priority intent for queue_send
// {mode: interrupt} (plan 2.3b step 1) over the shared active-mode send
// mirror (inject.go injectSendMirror): validation, digest, receipt-spine
// replay, ref classification, caps, the aggregate intent row and the
// Phase P-shaped ref reservation. The caller claims (ClaimInterrupt) and
// signals only when the returned Result.Fresh is true — a replay settles
// from the durable receipt and must never re-signal.
func (s *Store) Interrupt(ctx context.Context, h *sql.DB, op Send) (Result, error) {
	return s.injectSendMirror(ctx, h, op, func(p Payload) Payload {
		p.Interrupt = &InterruptIntent{TargetToken: op.TargetToken}
		return p
	})
}

// InterruptClaim is the held settlement transaction of one CLAIMED intent
// (plan 2.3b step 2): the writer is held from the claim through the
// signal callback (which does no DB IO) to the Confirm/Expire commit, so
// no cross-process reconciler can win the row in between.
type InterruptClaim struct {
	s          *Store
	tx         *sql.Tx
	q          *db.Queries
	sessionID  string
	clientOpID string
	row        db.WebQueueOp
}

// ClaimInterrupt claims ONE accepted, unconfirmed intent with a guarded
// write (fresh deadline) before the caller signals. Returns (nil, res,
// nil) when the intent is already settled — res carries the settled
// receipt and the caller must NOT signal. The caller MUST call exactly
// one of Confirm, Expire or Abort.
func (s *Store) ClaimInterrupt(ctx context.Context, h *sql.DB, sessionID, clientOpID string) (*InterruptClaim, Result, error) {
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return nil, Result{}, fmt.Errorf("queue interrupt claim: begin tx: %w", err)
	}
	q := db.New(tx)
	fail := func(err error) (*InterruptClaim, Result, error) {
		_ = tx.Rollback() //nolint:errcheck
		return nil, Result{}, err
	}
	row, err := resolveReceipt(ctx, q, sessionID, clientOpID)
	if isNoRows(err) {
		return fail(refuse(RefusalNotFound, "", "", 0))
	}
	if err != nil {
		return fail(err)
	}
	if row.Outcome != string(OutcomeAccepted) {
		// Already settled (confirmed, expired or reconciled): the delayed
		// sender must never signal — answer from the receipt.
		res, serr := s.settle(ctx, q, row)
		if serr != nil {
			return fail(serr)
		}
		_ = tx.Rollback() //nolint:errcheck
		return nil, res, nil
	}
	now := s.now()
	n, err := q.ClaimWebQueueInterruptIntent(ctx, db.ClaimWebQueueInterruptIntentParams{
		UpdatedAt: now,
		SessionID: sessionID,
		ID:        row.ItemID,
	})
	if err != nil {
		return fail(err)
	}
	if n == 0 {
		// A reconciler or another writer won. Our transaction's read
		// snapshot may predate that commit, so re-read the receipt on a
		// FRESH (post-rollback) query before answering.
		_ = tx.Rollback() //nolint:errcheck
		fresh := db.New(h)
		row2, rerr := resolveReceipt(ctx, fresh, sessionID, clientOpID)
		if isNoRows(rerr) {
			return nil, Result{}, refuse(RefusalNotFound, "", "", 0)
		}
		if rerr != nil {
			return nil, Result{}, rerr
		}
		res, serr := s.settle(ctx, fresh, row2)
		return nil, res, serr
	}
	return &InterruptClaim{
		s: s, tx: tx, q: q, sessionID: sessionID, clientOpID: clientOpID, row: row,
	}, Result{}, nil
}

// Abort releases the claim without settling (rollback; the intent stays
// leased under its refreshed deadline until the grace passes).
func (c *InterruptClaim) Abort() {
	if c != nil && c.tx != nil {
		_ = c.tx.Rollback() //nolint:errcheck
		c.tx = nil
	}
}

// Confirm makes the claimed intent runnable (plan 2.3b step 2): pending
// with the durable webQueuePriority marker (dispatcher's
// oldest-priority-alone admission, step 4), refs canceled, receipt
// dispatched. Commits the held transaction.
func (c *InterruptClaim) Confirm(ctx context.Context) (Result, error) {
	res, err := c.confirm(ctx)
	if cerr := c.finish(err == nil); cerr != nil && err == nil {
		return Result{}, cerr
	}
	return res, err
}

func (c *InterruptClaim) confirm(ctx context.Context) (Result, error) {
	fail := func(err error) (Result, error) {
		return Result{}, err
	}
	intentRow, err := c.q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: c.sessionID, ID: c.row.ItemID})
	if isNoRows(err) {
		return fail(refuse(RefusalNotFound, "", c.row.ItemID, 0))
	}
	if err != nil {
		return fail(err)
	}
	payload, err := unmarshalPayload(intentRow.PayloadJson)
	if err != nil {
		return fail(err)
	}
	if payload.Interrupt == nil {
		return fail(fmt.Errorf("queue interrupt: %s carries no intent marker", c.row.ItemID))
	}
	// Marker swap: the token marker leaves, the durable priority marker
	// stays (survives restarts; plan 2.3b step 4).
	payload.Interrupt = nil
	payload.Priority = true
	cleaned, err := marshalPayload(payload)
	if err != nil {
		return fail(err)
	}
	now := c.s.now()
	n, err := c.q.ConfirmWebQueueInterruptIntent(ctx, db.ConfirmWebQueueInterruptIntentParams{
		PayloadJson: cleaned,
		UpdatedAt:   now,
		SessionID:   c.sessionID,
		ID:          c.row.ItemID,
	})
	if err != nil {
		return fail(err)
	}
	if n == 0 {
		// Defense-in-depth: the intent left its hold mid-window (a
		// reconciler won against a stalled claim) — never settle dispatch.
		return fail(refuse(RefusalConflict, ReasonFrozen, c.row.ItemID, 0))
	}
	if _, err := c.q.FoldWebQueueReservedItems(ctx, db.FoldWebQueueReservedItemsParams{
		UpdatedAt:    now,
		SessionID:    c.sessionID,
		ExecutionID:  sql.NullString{String: c.row.ItemID, Valid: true},
		AttemptFence: sql.NullInt64{Int64: interruptIntentFence, Valid: true},
	}); err != nil {
		return fail(err)
	}
	if _, err := c.q.SetWebQueueOpsOutcomeForItem(ctx, db.SetWebQueueOpsOutcomeForItemParams{
		Outcome:   string(OutcomeDispatched),
		SettledAt: now,
		SessionID: c.sessionID,
		ItemID:    c.row.ItemID,
	}); err != nil {
		return fail(err)
	}
	return c.s.readResult(ctx, c.q, c.sessionID, c.row.ItemID, c.clientOpID, OutcomeDispatched, c.row.OpDigest, now)
}

// Expire releases a claimed intent whose exact-token cancel was
// deterministically stale BEFORE the signal (plan 2.3b step 2 tail): refs
// restored to their prior pending states, receipt
// expired{generation_gone} — a stale snapshot never cancels a newer turn
// and never loses the work. Commits the held transaction.
func (c *InterruptClaim) Expire(ctx context.Context) (Result, error) {
	res, err := c.expire(ctx)
	if cerr := c.finish(err == nil); cerr != nil && err == nil {
		return Result{}, cerr
	}
	return res, err
}

func (c *InterruptClaim) expire(ctx context.Context) (Result, error) {
	now := c.s.now()
	if _, err := c.q.CancelWebQueueInterruptIntent(ctx, db.CancelWebQueueInterruptIntentParams{
		LastError: sql.NullString{String: ReasonGenerationGone, Valid: true},
		UpdatedAt: now,
		SessionID: c.sessionID,
		ID:        c.row.ItemID,
	}); err != nil {
		return Result{}, err
	}
	// Release restores the reserved items to their prior states (plan
	// 2.3b step 1: on any non-consumed release the reservation is dropped).
	if _, err := c.q.UnfreezeWebQueueExecution(ctx, db.UnfreezeWebQueueExecutionParams{
		UpdatedAt:    now,
		SessionID:    c.sessionID,
		ExecutionID:  sql.NullString{String: c.row.ItemID, Valid: true},
		AttemptFence: sql.NullInt64{Int64: interruptIntentFence, Valid: true},
	}); err != nil {
		return Result{}, err
	}
	if _, err := c.q.SetWebQueueOpsOutcomeForItem(ctx, db.SetWebQueueOpsOutcomeForItemParams{
		Outcome:   string(OutcomeExpired),
		SettledAt: now,
		SessionID: c.sessionID,
		ItemID:    c.row.ItemID,
	}); err != nil {
		return Result{}, err
	}
	return c.s.readResult(ctx, c.q, c.sessionID, c.row.ItemID, c.clientOpID, OutcomeExpired, c.row.OpDigest, now)
}

// finish commits on success and rolls back on failure exactly once.
func (c *InterruptClaim) finish(commit bool) error {
	if c.tx == nil {
		return nil
	}
	tx := c.tx
	c.tx = nil
	if !commit {
		return tx.Rollback()
	}
	return tx.Commit()
}

// ConfirmInterrupt claims and confirms one accepted intent in one call
// (store-level convenience over ClaimInterrupt + Confirm). A settled
// intent answers from its receipt.
func (s *Store) ConfirmInterrupt(ctx context.Context, h *sql.DB, sessionID, clientOpID string) (Result, error) {
	claim, settled, err := s.ClaimInterrupt(ctx, h, sessionID, clientOpID)
	if err != nil {
		return Result{}, err
	}
	if claim == nil {
		return settled, nil
	}
	return claim.Confirm(ctx)
}

// ExpireInterrupt claims and expires one accepted intent in one call. A
// settled intent answers from its receipt.
func (s *Store) ExpireInterrupt(ctx context.Context, h *sql.DB, sessionID, clientOpID string) (Result, error) {
	claim, settled, err := s.ClaimInterrupt(ctx, h, sessionID, clientOpID)
	if err != nil {
		return Result{}, err
	}
	if claim == nil {
		return settled, nil
	}
	return claim.Expire(ctx)
}

// ReconcileIntents is the branch-6 cross-process signal-window
// reconciliation for ONE owned session (plan 2.3b step 3). Only
// ABANDONED intents are reconciled: the guarded
// AbandonWebQueueInterruptIntent write wins only against an expired
// (updated_at deadline passed), unconfirmed, unpromoted intent, and its
// affected-rows answer decides — a live sender's claim re-arms the
// deadline and holds the writer, so a reconciler can never take an
// intent whose signal is in flight, and a delayed sender whose claim
// lost never signals. The aggregate becomes retryable UNCERTAIN with the
// interrupt marker stripped (draft text + attachment descriptors, and
// their committed blobs, survive for queue_retry and GC); the reserved
// refs settle uncertain; the receipt settles uncertain. It never
// auto-runs. The caller holds the workspace-ownership predicate (plan
// 2.2/4.6).
func (e *Executor) ReconcileIntents(ctx context.Context, sessionID string) (int64, error) {
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("queue intent reconciliation handles: %w", err)
	}
	defer release()
	q := db.New(h)
	now := e.clock().Unix()
	deadline := now - intentReservationGraceSeconds
	rows, err := q.ListWebQueueAbandonedIntents(ctx, db.ListWebQueueAbandonedIntentsParams{
		SessionID: sessionID,
		Deadline:  deadline,
	})
	if err != nil {
		return 0, err
	}
	var reconciled int64
	for _, candidate := range rows {
		tx, err := h.BeginTx(ctx, nil)
		if err != nil {
			return reconciled, fmt.Errorf("begin tx: %w", err)
		}
		tq := db.New(tx)
		won, err := func() (bool, error) {
			intentRow, err := tq.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: sessionID, ID: candidate.ID})
			if err != nil {
				return false, err
			}
			payload, err := unmarshalPayload(intentRow.PayloadJson)
			if err != nil {
				return false, err
			}
			if payload.Interrupt == nil {
				return false, fmt.Errorf("queue interrupt: %s carries no intent marker", candidate.ID)
			}
			payload.Interrupt = nil
			cleaned, err := marshalPayload(payload)
			if err != nil {
				return false, err
			}
			// The guarded claim decides: 0 rows means a live sender's
			// claim/confirm/expire won between the listing and now.
			n, err := tq.AbandonWebQueueInterruptIntent(ctx, db.AbandonWebQueueInterruptIntentParams{
				LastError:   sql.NullString{String: reasonInterruptUnknown, Valid: true},
				PayloadJson: cleaned,
				UpdatedAt:   now,
				SessionID:   sessionID,
				ID:          candidate.ID,
				Deadline:    deadline,
			})
			if err != nil {
				return false, err
			}
			if n == 0 {
				return false, nil
			}
			if _, err := tq.FailWebQueueReservedItems(ctx, db.FailWebQueueReservedItemsParams{
				LastError:    sql.NullString{String: reasonInterruptUnknown, Valid: true},
				UpdatedAt:    now,
				SessionID:    sessionID,
				ExecutionID:  sql.NullString{String: candidate.ID, Valid: true},
				AttemptFence: sql.NullInt64{Int64: interruptIntentFence, Valid: true},
			}); err != nil {
				return false, err
			}
			if _, err := tq.SetWebQueueOpsOutcomeForItem(ctx, db.SetWebQueueOpsOutcomeForItemParams{
				Outcome:   string(OutcomeUncertain),
				SettledAt: now,
				SessionID: sessionID,
				ItemID:    candidate.ID,
			}); err != nil {
				return false, err
			}
			return true, nil
		}()
		if err != nil {
			_ = tx.Rollback() //nolint:errcheck
			return reconciled, err
		}
		if !won {
			_ = tx.Rollback() //nolint:errcheck
			continue
		}
		if err := tx.Commit(); err != nil {
			return reconciled, fmt.Errorf("commit: %w", err)
		}
		reconciled++
	}
	return reconciled, nil
}
