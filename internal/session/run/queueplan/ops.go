package queueplan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/PHPCraftdream/rush/internal/store/db"
)

// ItemRef is one queue_send item reference (plan 2.1).
type ItemRef struct {
	ItemID         string
	ExpectRevision int64
}

// Draft is the queue_send draft (plan 2.1).
type Draft struct {
	Content     string
	Attachments []Attachment
}

// Send is a queue_send(mode: idle) request (plan 2.1, 4.3): the atomic
// combined mutation that CAS-validates the referenced pending items and
// folds them plus the draft into one new pending aggregate item.
type Send struct {
	SessionID   string
	ClientOpID  string
	Mode        string
	TargetToken string
	Refs        []ItemRef
	Draft       Draft
}

// settle replays a stored receipt into a Result: the receipt always
// outlives its item, so a missing item is an invariant violation.
func (s *Store) settle(ctx context.Context, q *db.Queries, row db.WebQueueOp) (Result, error) {
	itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{
		SessionID: row.SessionID, ID: row.ItemID,
	})
	if err != nil {
		return Result{}, fmt.Errorf("receipt %s/%s item %s: %w",
			row.SessionID, row.ClientOpID, row.ItemID, err)
	}
	item, err := itemFromRow(itemRow)
	if err != nil {
		return Result{}, err
	}
	return Result{Item: item, Receipt: receiptFromRow(row)}, nil
}

// editCapacity is the edit/remove budget (sec.1.1): the reserve capped by
// twice the live backlog, plus deletion credits from removed items.
func (s *Store) editCapacity(ctx context.Context, q *db.Queries, sessionID string) (int64, error) {
	pending, err := q.CountWebQueuePendingItems(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	credits, err := q.CountWebQueueCanceledItems(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	reserve := s.quota.EditRemoveReserve
	if half := 2 * pending; half < reserve {
		reserve = half
	}
	return reserve + credits, nil
}

// classifyEdit names the refusal for a lost edit CAS (sec.3.3: only a
// pending row edits; leased/executing are frozen, later states are past
// the edit line).
func classifyEdit(row db.WebQueueItem, expectRevision int64) error {
	if row.State != StatePending {
		if row.State == StateLeased || row.State == StateExecuting {
			return refuse(RefusalConflict, ReasonFrozen, row.ID, row.Revision)
		}
		return refuse(RefusalConflict, ReasonNotEditable, row.ID, row.Revision)
	}
	if row.Revision != expectRevision {
		return refuse(RefusalConflict, ReasonRevisionMismatch, row.ID, row.Revision)
	}
	return nil
}

// classifyRemove names the refusal for a lost remove CAS (sec.3.3:
// pending, failed and uncertain are removable; leased/executing are
// frozen; done is terminal and canceled is already removed).
func classifyRemove(row db.WebQueueItem, expectRevision int64) error {
	switch row.State {
	case StatePending, StateFailed, StateUncertain:
		if row.Revision != expectRevision {
			return refuse(RefusalConflict, ReasonRevisionMismatch, row.ID, row.Revision)
		}
		return nil
	case StateLeased, StateExecuting:
		return refuse(RefusalConflict, ReasonFrozen, row.ID, row.Revision)
	case StateDone, StateCanceled:
		return refuse(RefusalConflict, ReasonNotRemovable, row.ID, row.Revision)
	default:
		return refuse(RefusalConflict, ReasonNotRemovable, row.ID, row.Revision)
	}
}

// classifyRetry names the refusal for a lost retry CAS (sec.3.1: only
// failed/uncertain items are retried).
func classifyRetry(row db.WebQueueItem, expectRevision int64) error {
	if row.State != StateFailed && row.State != StateUncertain {
		return refuse(RefusalConflict, ReasonNotRetryable, row.ID, row.Revision)
	}
	if row.Revision != expectRevision {
		return refuse(RefusalConflict, ReasonRevisionMismatch, row.ID, row.Revision)
	}
	return nil
}

// classifyFoldRef names the refusal for a queue_send reference (plan 3.3,
// 4.3): only a pending row folds into an aggregate; leased/executing are
// frozen, failed/uncertain/canceled rows leave the queue only via retry or
// remove.
func classifyFoldRef(row db.WebQueueItem, expectRevision int64) error {
	if row.State != StatePending {
		if row.State == StateLeased || row.State == StateExecuting {
			return refuse(RefusalConflict, ReasonFrozen, row.ID, row.Revision)
		}
		return refuse(RefusalConflict, ReasonNotFoldable, row.ID, row.Revision)
	}
	if row.Revision != expectRevision {
		return refuse(RefusalConflict, ReasonRevisionMismatch, row.ID, row.Revision)
	}
	return nil
}

// Admit validates and inserts one pending item with its receipt in a
// single transaction (sec.2.1): replay settles before any quota or state
// check, and the attachment cap is a quota check that runs after it.
func (s *Store) Admit(ctx context.Context, h *sql.DB, op Admit) (Result, error) {
	if op.SessionID == "" {
		return Result{}, errors.New("queue enqueue: empty session id")
	}
	if op.ClientOpID == "" {
		return Result{}, errors.New("queue enqueue: empty client op id")
	}
	// Verified sha256s are pure functions of the request: digest before tx (sec.3.1).
	atts, err := verifyAttachments(op.Attachments)
	if err != nil {
		return Result{}, err
	}
	digestFields := append([]string{op.Content}, attachmentDigestFields(atts)...)
	digest := digestOp(OpEnqueue, digestFields...)

	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)
	if err := checkSession(ctx, q, op.SessionID); err != nil {
		return Result{}, err
	}

	// Replay settles before any quota check (sec.3.1).
	row, err := resolveReceipt(ctx, q, op.SessionID, op.ClientOpID)
	switch {
	case err == nil:
		if row.OpDigest != digest {
			return Result{}, refuse(RefusalOpMismatch, ReasonDigestMismatch, row.ItemID, 0)
		}
		res, err := s.settle(ctx, q, row)
		if err != nil {
			return Result{}, err
		}
		if err := tx.Commit(); err != nil {
			return Result{}, fmt.Errorf("commit: %w", err)
		}
		return res, nil
	case !isNoRows(err):
		return Result{}, err
	}

	// The attachment cap is a quota check: it runs after the replay
	// resolution so a replayed op always settles from its receipt
	// (sec.3.1), whatever the current limit says.
	if len(op.Attachments) > s.quota.MaxAttachments {
		return Result{}, refuse(RefusalQuota, ReasonAttachmentCap, "", 0)
	}

	// Lifetime cap on accepted mutations (sec.1.1).
	receipts, err := q.CountWebQueueMutationReceipts(ctx, op.SessionID)
	if err != nil {
		return Result{}, err
	}
	if receipts >= s.quota.LifetimeMutations {
		return Result{}, refuse(RefusalQuota, ReasonLifetimeCap, "", 0)
	}
	// Pending cap (sec.4.1).
	pending, err := q.CountWebQueuePendingItems(ctx, op.SessionID)
	if err != nil {
		return Result{}, err
	}
	if pending >= s.quota.PendingItems {
		return Result{}, refuse(RefusalQuota, ReasonPendingCap, "", 0)
	}

	descriptors := make([]AttachmentDescriptor, 0, len(atts))
	for _, att := range atts {
		d, err := s.stageBlobInTx(ctx, q, op.SessionID, att)
		if err != nil {
			return Result{}, err
		}
		descriptors = append(descriptors, d)
	}
	payloadJSON, err := marshalPayload(Payload{Content: op.Content, Attachments: descriptors})
	if err != nil {
		return Result{}, err
	}
	seq, err := q.NextWebQueueItemSeq(ctx, op.SessionID)
	if err != nil {
		return Result{}, err
	}
	id := "wq_" + uuid.NewString()
	now := s.now()
	if _, err := q.InsertWebQueueItem(ctx, db.InsertWebQueueItemParams{
		ID:          id,
		SessionID:   op.SessionID,
		ClientOpID:  op.ClientOpID,
		Seq:         seq,
		PayloadJson: payloadJSON,
		OpDigest:    digest,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		if !isNoRows(err) {
			return Result{}, err
		}
		// Another writer admitted the exact op between the receipt read
		// and the insert: re-read and settle (sec.3.1).
		row, err := resolveReceipt(ctx, q, op.SessionID, op.ClientOpID)
		if err != nil {
			return Result{}, fmt.Errorf("replay after insert conflict: %w", err)
		}
		res, err := s.settle(ctx, q, row)
		return settleReplay(tx, res, err)
	}
	// Attach the committed blobs to the new item (sec.4.2).
	for _, d := range descriptors {
		if _, err := q.CommitWebQueueBlob(ctx, db.CommitWebQueueBlobParams{
			CommittedItemID: sql.NullString{String: id, Valid: true},
			SessionID:       op.SessionID,
			Sha256:          d.SHA256,
		}); err != nil {
			return Result{}, err
		}
	}
	if err := q.InsertWebQueueOpReceipt(ctx, db.InsertWebQueueOpReceiptParams{
		SessionID:  op.SessionID,
		ClientOpID: op.ClientOpID,
		ItemID:     id,
		Outcome:    string(OutcomeAccepted),
		OpDigest:   digest,
		SettledAt:  now,
	}); err != nil {
		return Result{}, err
	}
	res, err := s.readResult(ctx, q, op.SessionID, id, op.ClientOpID, OutcomeAccepted, digest, now)
	if err != nil {
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// readResult re-reads the item and assembles the accepted Result.
func (s *Store) readResult(ctx context.Context, q *db.Queries, sessionID, itemID, clientOpID string, outcome Outcome, digest string, now int64) (Result, error) {
	row, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: sessionID, ID: itemID})
	if err != nil {
		return Result{}, err
	}
	item, err := itemFromRow(row)
	if err != nil {
		return Result{}, err
	}
	return Result{Item: item, Receipt: Receipt{
		SessionID:  sessionID,
		ClientOpID: clientOpID,
		ItemID:     itemID,
		Outcome:    outcome,
		OpDigest:   digest,
		SettledAt:  time.Unix(now, 0).UTC(),
	}}, nil
}

// pendingMutation is the shared spine of Edit/Remove/Retry: digest, tx,
// replay settlement, then per-op checks before the CAS (sec.3.1, sec.3.3).
func (s *Store) beginMutate(ctx context.Context, h *sql.DB, sessionID, clientOpID string) (*sql.Tx, *db.Queries, db.WebQueueOp, bool, error) {
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, db.WebQueueOp{}, false, fmt.Errorf("begin tx: %w", err)
	}
	q := db.New(tx)
	if err := checkSession(ctx, q, sessionID); err != nil {
		_ = tx.Rollback() //nolint:errcheck
		return nil, nil, db.WebQueueOp{}, false, err
	}
	row, err := resolveReceipt(ctx, q, sessionID, clientOpID)
	switch {
	case err == nil:
		return tx, q, row, true, nil // replay: caller settles (sec.3.3: even on a frozen row)
	case !isNoRows(err):
		_ = tx.Rollback() //nolint:errcheck
		return nil, nil, db.WebQueueOp{}, false, err
	}
	return tx, q, db.WebQueueOp{}, false, nil
}

// settleReplay answers from a committed receipt after discarding this
// transaction's own writes -- a replayed op changes nothing.
func settleReplay(tx *sql.Tx, res Result, err error) (Result, error) {
	_ = tx.Rollback() //nolint:errcheck
	if err != nil {
		return Result{}, err
	}
	return res, nil
}

// Edit CAS-edits the content of a pending row: only a pending row edits
// (sec.3.3); the CAS predicate decides under concurrency.
func (s *Store) Edit(ctx context.Context, h *sql.DB, op Edit) (Result, error) {
	if err := validateOp(op.SessionID, op.ClientOpID, op.ItemID); err != nil {
		return Result{}, fmt.Errorf("queue edit: %w", err)
	}
	digest := digestOp(OpEdit, op.ItemID, strconv.FormatInt(op.ExpectRevision, 10), op.Content)
	tx, q, row, replay, err := s.beginMutate(ctx, h, op.SessionID, op.ClientOpID)
	if err != nil {
		return Result{}, err
	}
	if replay {
		if row.OpDigest != digest {
			return settleReplay(tx, Result{}, refuse(RefusalOpMismatch, ReasonDigestMismatch, row.ItemID, 0))
		}
		res, err := s.settle(ctx, q, row)
		return settleReplay(tx, res, err)
	}
	// Refusals roll back: nothing is written (sec.1.1).
	fail := func(err error) (Result, error) {
		_ = tx.Rollback() //nolint:errcheck
		return Result{}, err
	}
	itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: op.SessionID, ID: op.ItemID})
	if isNoRows(err) {
		return fail(refuse(RefusalNotFound, "", op.ItemID, 0))
	}
	if err != nil {
		return fail(err)
	}
	// Edit/remove budget (sec.1.1). Removes skip this: each removal grants
	// its own deletion credit.
	usage, err := q.CountWebQueueEditRemoveUsage(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	capacity, err := s.editCapacity(ctx, q, op.SessionID)
	if err != nil {
		return fail(err)
	}
	payload, err := unmarshalPayload(itemRow.PayloadJson)
	if err != nil {
		return fail(err)
	}
	payload.Content = op.Content // attachments unchanged
	newJSON, err := marshalPayload(payload)
	if err != nil {
		return fail(err)
	}
	now := s.now()
	n, err := q.UpdateWebQueueItemEditCAS(ctx, db.UpdateWebQueueItemEditCASParams{
		PayloadJson: newJSON,
		UpdatedAt:   now,
		SessionID:   op.SessionID,
		ID:          op.ItemID,
		Revision:    op.ExpectRevision,
	})
	if err != nil {
		return fail(err)
	}
	if n == 0 {
		// The SQL predicate is the authority: name the refusal from the
		// row the CAS actually saw (sec.3.3).
		itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: op.SessionID, ID: op.ItemID})
		if isNoRows(err) {
			return fail(refuse(RefusalNotFound, "", op.ItemID, 0))
		}
		if err != nil {
			return fail(err)
		}
		if err := classifyEdit(itemRow, op.ExpectRevision); err != nil {
			return fail(err)
		}
		return fail(errors.New("queue edit: CAS lost without state change"))
	}
	// Checked after the CAS so a frozen or finished row is named as such
	// (sec.3.3); the rollback undoes the CAS.
	if usage+1 > capacity {
		return fail(refuse(RefusalQuota, ReasonEditBudget, op.ItemID, 0))
	}
	if err := q.InsertWebQueueOpReceipt(ctx, db.InsertWebQueueOpReceiptParams{
		SessionID:  op.SessionID,
		ClientOpID: op.ClientOpID,
		ItemID:     op.ItemID,
		Outcome:    string(OutcomeAccepted),
		OpDigest:   digest,
		SettledAt:  now,
	}); err != nil {
		return fail(err)
	}
	res, err := s.readResult(ctx, q, op.SessionID, op.ItemID, op.ClientOpID, OutcomeAccepted, digest, now)
	if err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// Remove cancels a removable row: a pending, failed or uncertain row may
// be removed (sec.3.3); done is terminal and canceled is already removed.
// The row is retained as canceled history. It draws on reserved capacity
// and is answered even under quota_limited (sec.1.1).
func (s *Store) Remove(ctx context.Context, h *sql.DB, op Remove) (Result, error) {
	if err := validateOp(op.SessionID, op.ClientOpID, op.ItemID); err != nil {
		return Result{}, fmt.Errorf("queue remove: %w", err)
	}
	digest := digestOp(OpRemove, op.ItemID, strconv.FormatInt(op.ExpectRevision, 10))
	tx, q, row, replay, err := s.beginMutate(ctx, h, op.SessionID, op.ClientOpID)
	if err != nil {
		return Result{}, err
	}
	if replay {
		if row.OpDigest != digest {
			return settleReplay(tx, Result{}, refuse(RefusalOpMismatch, ReasonDigestMismatch, row.ItemID, 0))
		}
		res, err := s.settle(ctx, q, row)
		return settleReplay(tx, res, err)
	}
	fail := func(err error) (Result, error) {
		_ = tx.Rollback() //nolint:errcheck
		return Result{}, err
	}
	// The SQL predicate is the authority; Go goes straight to the CAS.
	now := s.now()
	n, err := q.UpdateWebQueueItemRemoveCAS(ctx, db.UpdateWebQueueItemRemoveCASParams{
		UpdatedAt: now,
		SessionID: op.SessionID,
		ID:        op.ItemID,
		Revision:  op.ExpectRevision,
	})
	if err != nil {
		return fail(err)
	}
	if n == 0 {
		// The SQL predicate is the authority: name the refusal from the
		// row the CAS actually saw (sec.3.3: pending, failed and uncertain
		// are removable).
		itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: op.SessionID, ID: op.ItemID})
		if isNoRows(err) {
			return fail(refuse(RefusalNotFound, "", op.ItemID, 0))
		}
		if err != nil {
			return fail(err)
		}
		if err := classifyRemove(itemRow, op.ExpectRevision); err != nil {
			return fail(err)
		}
		return fail(errors.New("queue remove: CAS lost without state change"))
	}
	if err := q.InsertWebQueueOpReceipt(ctx, db.InsertWebQueueOpReceiptParams{
		SessionID:  op.SessionID,
		ClientOpID: op.ClientOpID,
		ItemID:     op.ItemID,
		Outcome:    string(OutcomeAccepted),
		OpDigest:   digest,
		SettledAt:  now,
	}); err != nil {
		return fail(err)
	}
	res, err := s.readResult(ctx, q, op.SessionID, op.ItemID, op.ClientOpID, OutcomeAccepted, digest, now)
	if err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// Retry re-enqueues a failed/uncertain item as a new pending item with a
// fresh identity and the retry digest (sec.3.1); the retry CAS predicate
// decides under concurrency.
func (s *Store) Retry(ctx context.Context, h *sql.DB, op Retry) (Result, error) {
	if err := validateOp(op.SessionID, op.ClientOpID, op.ItemID); err != nil {
		return Result{}, fmt.Errorf("queue retry: %w", err)
	}
	digest := digestOp(OpRetry, op.ItemID, strconv.FormatInt(op.ExpectRevision, 10))
	tx, q, row, replay, err := s.beginMutate(ctx, h, op.SessionID, op.ClientOpID)
	if err != nil {
		return Result{}, err
	}
	if replay {
		if row.OpDigest != digest {
			return settleReplay(tx, Result{}, refuse(RefusalOpMismatch, ReasonDigestMismatch, row.ItemID, 0))
		}
		res, err := s.settle(ctx, q, row)
		return settleReplay(tx, res, err)
	}
	fail := func(err error) (Result, error) {
		_ = tx.Rollback() //nolint:errcheck
		return Result{}, err
	}
	itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: op.SessionID, ID: op.ItemID})
	if isNoRows(err) {
		return fail(refuse(RefusalNotFound, "", op.ItemID, 0))
	}
	if err != nil {
		return fail(err)
	}
	// The retry CAS serializes against concurrent retries/promotions (sec.3.1).
	n, err := q.BumpWebQueueItemRetryCAS(ctx, db.BumpWebQueueItemRetryCASParams{
		UpdatedAt: s.now(),
		SessionID: op.SessionID,
		ID:        op.ItemID,
		Revision:  op.ExpectRevision,
	})
	if err != nil {
		return fail(err)
	}
	if n == 0 {
		// The SQL predicate is the authority: name the refusal from the
		// row the CAS actually saw (sec.3.1: only failed/uncertain retry).
		itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: op.SessionID, ID: op.ItemID})
		if isNoRows(err) {
			return fail(refuse(RefusalNotFound, "", op.ItemID, 0))
		}
		if err != nil {
			return fail(err)
		}
		if err := classifyRetry(itemRow, op.ExpectRevision); err != nil {
			return fail(err)
		}
		return fail(errors.New("queue retry: CAS lost without state change"))
	}
	// Retry consumes lifetime and pending budget like a fresh enqueue (sec.1.1).
	receipts, err := q.CountWebQueueMutationReceipts(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	if receipts >= s.quota.LifetimeMutations {
		return fail(refuse(RefusalQuota, ReasonLifetimeCap, op.ItemID, 0))
	}
	pending, err := q.CountWebQueuePendingItems(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	if pending >= s.quota.PendingItems {
		return fail(refuse(RefusalQuota, ReasonPendingCap, op.ItemID, 0))
	}
	seq, err := q.NextWebQueueItemSeq(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	newID := "wq_" + uuid.NewString()
	now := s.now()
	// Same payload text/descriptors, retry digest, no execution identity
	// (execution_id/attempt_fence stay null; revision defaults to 1) (sec.3.1).
	if _, err := q.InsertWebQueueItem(ctx, db.InsertWebQueueItemParams{
		ID:          newID,
		SessionID:   op.SessionID,
		ClientOpID:  op.ClientOpID,
		Seq:         seq,
		PayloadJson: itemRow.PayloadJson,
		OpDigest:    digest,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		if !isNoRows(err) {
			return fail(err)
		}
		// Defensive duplicate op id: re-read and settle.
		row, err := resolveReceipt(ctx, q, op.SessionID, op.ClientOpID)
		if err != nil {
			return fail(fmt.Errorf("replay after insert conflict: %w", err))
		}
		res, err := s.settle(ctx, q, row)
		return settleReplay(tx, res, err)
	}
	if err := q.InsertWebQueueOpReceipt(ctx, db.InsertWebQueueOpReceiptParams{
		SessionID:  op.SessionID,
		ClientOpID: op.ClientOpID,
		ItemID:     newID,
		Outcome:    string(OutcomeAccepted),
		OpDigest:   digest,
		SettledAt:  now,
	}); err != nil {
		return fail(err)
	}
	res, err := s.readResult(ctx, q, op.SessionID, newID, op.ClientOpID, OutcomeAccepted, digest, now)
	if err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// Receipts answers queue_status (sec.2.1): receipts found for clientOpIDs,
// in input order; unknown ids are absent. A deleted session answers typed
// not-found (sec.4.5).
func (s *Store) Receipts(ctx context.Context, h *sql.DB, sessionID string, clientOpIDs []string) ([]Receipt, error) {
	if sessionID == "" {
		return nil, errors.New("queue receipts: empty session id")
	}
	tx, err := h.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)
	if err := checkSession(ctx, q, sessionID); err != nil {
		return nil, err
	}
	out := make([]Receipt, 0, len(clientOpIDs))
	for _, id := range clientOpIDs {
		row, err := resolveReceipt(ctx, q, sessionID, id)
		if isNoRows(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, receiptFromRow(row))
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return out, nil
}

// Send folds the referenced pending items and the draft into one new
// pending aggregate item in a single transaction (plan 2.1, 4.3, 4.4): the
// fold is eligible rows only (every ref must be pending at its expected
// revision), the aggregate inherits the refs' payload text in reference
// order followed by the draft, and the refs are retained as canceled
// history (the same terminal row shape queue_remove leaves). The aggregate
// is ordinary pending work: the dispatcher's ready prefix promotes it.
func (s *Store) Send(ctx context.Context, h *sql.DB, op Send) (Result, error) {
	if op.SessionID == "" {
		return Result{}, errors.New("queue send: empty session id")
	}
	if op.ClientOpID == "" {
		return Result{}, errors.New("queue send: empty client op id")
	}
	if len(op.Refs) == 0 && op.Draft.Content == "" && len(op.Draft.Attachments) == 0 {
		return Result{}, refuse(RefusalInvalid, ReasonEmptySend, "", 0)
	}
	// Verified sha256s are pure functions of the request: digest before tx (sec.3.1).
	atts, err := verifyAttachments(op.Draft.Attachments)
	if err != nil {
		return Result{}, err
	}
	digestFields := []string{op.Mode, op.TargetToken}
	for _, ref := range op.Refs {
		digestFields = append(digestFields, ref.ItemID, strconv.FormatInt(ref.ExpectRevision, 10))
	}
	digestFields = append(digestFields, op.Draft.Content)
	digestFields = append(digestFields, attachmentDigestFields(atts)...)
	digest := digestOp(OpSend, digestFields...)

	tx, q, row, replay, err := s.beginMutate(ctx, h, op.SessionID, op.ClientOpID)
	if err != nil {
		return Result{}, err
	}
	if replay {
		if row.OpDigest != digest {
			return settleReplay(tx, Result{}, refuse(RefusalOpMismatch, ReasonDigestMismatch, row.ItemID, 0))
		}
		res, err := s.settle(ctx, q, row)
		return settleReplay(tx, res, err)
	}
	fail := func(err error) (Result, error) {
		_ = tx.Rollback() //nolint:errcheck
		return Result{}, err
	}

	// Classify every ref before any write: eligible rows only (plan 4.3).
	for _, ref := range op.Refs {
		itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: op.SessionID, ID: ref.ItemID})
		if isNoRows(err) {
			return fail(refuse(RefusalNotFound, "", ref.ItemID, 0))
		}
		if err != nil {
			return fail(err)
		}
		if err := classifyFoldRef(itemRow, ref.ExpectRevision); err != nil {
			return fail(err)
		}
	}

	// Lifetime cap on accepted mutations (sec.1.1).
	receipts, err := q.CountWebQueueMutationReceipts(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	if receipts >= s.quota.LifetimeMutations {
		return fail(refuse(RefusalQuota, ReasonLifetimeCap, "", 0))
	}
	// Pending cap only when the fold does not free slots (sec.4.1).
	if len(op.Refs) == 0 {
		pending, err := q.CountWebQueuePendingItems(ctx, op.SessionID)
		if err != nil {
			return fail(err)
		}
		if pending >= s.quota.PendingItems {
			return fail(refuse(RefusalQuota, ReasonPendingCap, "", 0))
		}
	}

	// Aggregate payload: refs first, draft last (first-in order, plan 4.4).
	contents := []string{}
	descriptors := []AttachmentDescriptor{}
	for _, ref := range op.Refs {
		itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: op.SessionID, ID: ref.ItemID})
		if err != nil {
			return fail(err)
		}
		payload, err := unmarshalPayload(itemRow.PayloadJson)
		if err != nil {
			return fail(err)
		}
		contents = append(contents, payload.Content)
		descriptors = append(descriptors, payload.Attachments...)
	}
	for _, att := range atts {
		d, err := s.stageBlobInTx(ctx, q, op.SessionID, att)
		if err != nil {
			return fail(err)
		}
		descriptors = append(descriptors, d)
	}
	// The combined item obeys the per-item attachment cap (sec.4.1).
	if len(descriptors) > s.quota.MaxAttachments {
		return fail(refuse(RefusalQuota, ReasonAttachmentCap, "", 0))
	}
	if op.Draft.Content != "" {
		contents = append(contents, op.Draft.Content)
	}
	payloadJSON, err := marshalPayload(Payload{Content: strings.Join(contents, "\n\n"), Attachments: descriptors})
	if err != nil {
		return fail(err)
	}
	seq, err := q.NextWebQueueItemSeq(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	id := "wq_" + uuid.NewString()
	now := s.now()
	if _, err := q.InsertWebQueueItem(ctx, db.InsertWebQueueItemParams{
		ID:          id,
		SessionID:   op.SessionID,
		ClientOpID:  op.ClientOpID,
		Seq:         seq,
		PayloadJson: payloadJSON,
		OpDigest:    digest,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		if !isNoRows(err) {
			return fail(err)
		}
		// Defensive duplicate op id: re-read and settle.
		row, err := resolveReceipt(ctx, q, op.SessionID, op.ClientOpID)
		if err != nil {
			return fail(fmt.Errorf("replay after insert conflict: %w", err))
		}
		res, err := s.settle(ctx, q, row)
		return settleReplay(tx, res, err)
	}
	// Commit the draft's staged blobs to the aggregate (sec.4.2); the refs'
	// blobs are already committed.
	for _, att := range atts {
		if _, err := q.CommitWebQueueBlob(ctx, db.CommitWebQueueBlobParams{
			CommittedItemID: sql.NullString{String: id, Valid: true},
			SessionID:       op.SessionID,
			Sha256:          att.SHA256,
		}); err != nil {
			return fail(err)
		}
	}
	// Fold the refs into canceled history at their expected revisions.
	for _, ref := range op.Refs {
		n, err := q.UpdateWebQueueItemRemoveCAS(ctx, db.UpdateWebQueueItemRemoveCASParams{
			UpdatedAt: now,
			SessionID: op.SessionID,
			ID:        ref.ItemID,
			Revision:  ref.ExpectRevision,
		})
		if err != nil {
			return fail(err)
		}
		if n == 0 {
			// Name the refusal from the row the CAS actually saw (sec.3.3).
			itemRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: op.SessionID, ID: ref.ItemID})
			if isNoRows(err) {
				return fail(refuse(RefusalNotFound, "", ref.ItemID, 0))
			}
			if err != nil {
				return fail(err)
			}
			if err := classifyFoldRef(itemRow, ref.ExpectRevision); err != nil {
				return fail(err)
			}
			return fail(errors.New("queue send: CAS lost without state change"))
		}
	}
	if err := q.InsertWebQueueOpReceipt(ctx, db.InsertWebQueueOpReceiptParams{
		SessionID:  op.SessionID,
		ClientOpID: op.ClientOpID,
		ItemID:     id,
		Outcome:    string(OutcomeAccepted),
		OpDigest:   digest,
		SettledAt:  now,
	}); err != nil {
		return fail(err)
	}
	res, err := s.readResult(ctx, q, op.SessionID, id, op.ClientOpID, OutcomeAccepted, digest, now)
	if err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}
