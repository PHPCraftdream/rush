// Branch 7 durable inject intent (plan 2.3b of
// docs/plans/2026-12-26-web-server-queue-plan.md, "Inject — per-generation
// durable reservation recognized by the real consumer; no durable+volatile
// duplicate"). Flow:
//
//  1. Inject commits, in ONE transaction with NO transcript row: the exact
//     boot/epoch/generation intent (opaque wire token only — the RAM Call
//     pointer never serializes), the atomic draft retain (payload text +
//     committed blobs) and the item-ref reservation (the SAME pending →
//     leased freeze CAS as Phase P, reservation identity = the intent id,
//     fence 0 — the dispatcher cannot promote the refs mid-inject). Receipt
//     accepted. The deadline anchor is the row's untouched updated_at, the
//     shared interrupt shape (priority_intent.go).
//  2. There is NO signal and NO volatile duplicate: the real consumer's
//     PrepareStep — via the app bridge's drain, fenced by the ISSUED token
//     and the preparing generation — claims ConsumeInject, which
//     transactionally consumes the intent (guarded write onto the
//     possibly-started EXECUTING marker; the payload marker survives — the
//     send outcome is still ambiguous), folds the reserved refs to
//     canceled, and inserts the deterministic transcript row. The receipt
//     stays accepted until the caller's post-send ConfirmInject settles
//     the intent done (marker stripped) and the receipt dispatched. The
//     agent layer then splices the returned row through the existing
//     stepSplices / carriedSplices machinery
//     (internal/agent/agent_turn_step.go) — never appended to
//     prepared.Messages per step, never a second history row.
//  3. Expired before consumption (generation gone before the fenced
//     transaction — eager validation at queue_send, or the generation
//     advanced/completed before any PrepareStep saw it): the release
//     restores the reserved items to their prior pending states, drops the
//     reservation, keeps the retained draft recoverable in the canceled
//     intent's payload, settles the receipt expired{generation_gone} — no
//     transcript row, the model is explicitly NOT guaranteed to have seen
//     it. ReconcileInjects (pump scan + startup) drives the same release
//     for leased intents whose token is no longer live, and settles
//     executing intents whose token died before confirmation UNCERTAIN
//     (plan 2.3b step 4: the send outcome is unknown, never auto-replayed).
//     There are NO deadlines: liveness is the caller's RAM token predicate.
//     The generic plan-3.2 reconciliation never touches these rows: the
//     intent carries no execution identity and its refs carry the
//     reservation fence 0, both of which the generic scan skips.
package queueplan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// InjectIntent is the plan-2.3b payload marker: the opaque wire token
// (plan 2.3a) only — the RAM Call pointer never leaves the executor.
type InjectIntent struct {
	TargetToken string `json:"targetToken"`
}

// Sentinels of the fenced consume (plan 2.3b step 2/3). Both are skip
// conditions for the drain, never turn errors: the intent stays on its
// durable path (reconciliation/release), the preparing turn is untouched.
var (
	// ErrWebInjectIntentGone: the guarded consume lost — the intent was
	// already consumed or released. Never consumed twice.
	ErrWebInjectIntentGone = errors.New("queue inject: intent already consumed or released")
	// ErrWebInjectFenced: the intent's token is not the currently issued
	// generation token — deterministically stale BEFORE the fenced
	// transaction; the intent is left for the release/reconciliation path
	// (expired{generation_gone}), never spliced into a newer turn.
	ErrWebInjectFenced = errors.New("queue inject: intent token is not the current generation")
)

// injectSendMirror is the store half shared by the interrupt (branch 6) and
// inject (branch 7) active-mode sends: validation, digest, receipt-spine
// replay resolution, ref classification, caps, aggregate payload (refs
// first, draft last), the intent hold row, blob commits and the Phase
// P-shaped ref reservation. The marker parameter selects the payload
// marker; the caller owns every intent-specific semantic on top.
func (s *Store) injectSendMirror(ctx context.Context, h *sql.DB, op Send, marker func(Payload) Payload) (Result, error) {
	if op.SessionID == "" {
		return Result{}, errors.New("queue send: empty session id")
	}
	if op.ClientOpID == "" {
		return Result{}, errors.New("queue send: empty client op id")
	}
	if op.TargetToken == "" {
		return Result{}, refuse(RefusalInvalid, ReasonTokenRequired, "", 0)
	}
	if len(op.Refs) == 0 && op.Draft.Content == "" && len(op.Draft.Attachments) == 0 {
		return Result{}, refuse(RefusalInvalid, ReasonEmptySend, "", 0)
	}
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

	// Classify every ref before any write (plan 3.3): only pending rows
	// reserve; leased/executing are the typed frozen reject.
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

	// Lifetime cap on accepted mutations (plan 1.1).
	receipts, err := q.CountWebQueueMutationReceipts(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	if receipts >= s.quota.LifetimeMutations {
		return fail(refuse(RefusalQuota, ReasonLifetimeCap, "", 0))
	}
	// Pending budget through reserve → expire → confirm (plan 4.1): the
	// reserved refs leave pending (their slots free) and the intent adds
	// exactly one future pending row — counted once, never twice.
	pending, err := q.CountWebQueuePendingItems(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	if projected := pending - int64(len(op.Refs)) + 1; projected > s.quota.PendingItems {
		return fail(refuse(RefusalQuota, ReasonPendingCap, "", 0))
	}

	// The intent row IS the aggregate payload: refs first, draft last
	// (plan 4.4), plus the caller's opaque token marker (never a Call
	// pointer).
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
	// Blob staging enforces the sha reference (not_staged / sha_mismatch)
	// and the session staging budget (plan 4.1/4.2); commits land on the
	// intent item inside the same transaction.
	for _, att := range atts {
		d, err := s.stageBlobInTx(ctx, q, op.SessionID, att)
		if err != nil {
			return fail(err)
		}
		descriptors = append(descriptors, d)
	}
	if len(descriptors) > s.quota.MaxAttachments {
		return fail(refuse(RefusalQuota, ReasonAttachmentCap, "", 0))
	}
	if op.Draft.Content != "" {
		contents = append(contents, op.Draft.Content)
	}
	payloadJSON, err := marshalPayload(marker(Payload{
		Content:     strings.Join(contents, "\n\n"),
		Attachments: descriptors,
	}))
	if err != nil {
		return fail(err)
	}
	seq, err := q.NextWebQueueItemSeq(ctx, op.SessionID)
	if err != nil {
		return fail(err)
	}
	id := "wq_" + uuid.NewString()
	now := s.now()
	inserted, err := tx.ExecContext(ctx, intentReserveInsert,
		id, op.SessionID, op.ClientOpID, seq, payloadJSON, digest, now, now,
	)
	if err != nil {
		return fail(err)
	}
	if n, err := inserted.RowsAffected(); err == nil && n == 0 {
		// Defensive duplicate op id: re-read and settle (the receipt spine
		// above already resolved replays, so this is unreachable today).
		dup, err := resolveReceipt(ctx, q, op.SessionID, op.ClientOpID)
		if err != nil {
			return fail(fmt.Errorf("replay after insert conflict: %w", err))
		}
		dupRes, err := s.settle(ctx, q, dup)
		return settleReplay(tx, dupRes, err)
	}
	for _, att := range atts {
		if _, err := q.CommitWebQueueBlob(ctx, db.CommitWebQueueBlobParams{
			CommittedItemID: sql.NullString{String: id, Valid: true},
			SessionID:       op.SessionID,
			Sha256:          att.SHA256,
		}); err != nil {
			return fail(err)
		}
	}
	// Reserve the refs: the SAME pending -> leased freeze CAS as Phase P
	// (plan 2.3b step 1), reservation identity = the intent id, fence 0 —
	// a reservation, never a promoted execution (no pump row exists).
	for _, ref := range op.Refs {
		n, err := q.PromoteWebQueueItemCAS(ctx, db.PromoteWebQueueItemCASParams{
			ExecutionID:  sql.NullString{String: id, Valid: true},
			AttemptFence: sql.NullInt64{Int64: interruptIntentFence, Valid: true},
			UpdatedAt:    now,
			SessionID:    op.SessionID,
			ID:           ref.ItemID,
			Revision:     ref.ExpectRevision,
		})
		if err != nil {
			return fail(err)
		}
		if n == 0 {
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
			return fail(errors.New("queue send: reservation CAS lost without state change"))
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
	res.Fresh = true
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// Inject records the durable inject intent for queue_send {mode: inject}
// (plan 2.3b step 1). The caller then validates the presented token
// eagerly (the bridge's exact reconstruction): stale NOW means the intent
// is released immediately (ExpireInject) and the receipt answers
// expired{generation_gone}; a current token leaves consumption to the real
// consumer's fenced PrepareStep drain. A replay settles from the durable
// receipt and never re-arms anything.
func (s *Store) Inject(ctx context.Context, h *sql.DB, op Send) (Result, error) {
	return s.injectSendMirror(ctx, h, op, func(p Payload) Payload {
		p.Inject = &InjectIntent{TargetToken: op.TargetToken}
		return p
	})
}

// ExpireInject releases ONE accepted, unconsumed inject intent (plan 2.3b
// step 1 tail / step 3): the reserved refs return to their prior pending
// states, the reservation drops, the retained draft stays recoverable in
// the canceled intent's payload, and the receipt settles
// expired{generation_gone}. No transcript row — the model is explicitly
// not guaranteed to have seen it. An intent that was consumed or released
// in the meantime answers from its receipt.
func (s *Store) ExpireInject(ctx context.Context, h *sql.DB, sessionID, clientOpID string) (Result, error) {
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, fmt.Errorf("queue inject expire: begin tx: %w", err)
	}
	q := db.New(tx)
	fail := func(err error) (Result, error) {
		_ = tx.Rollback() //nolint:errcheck
		return Result{}, err
	}
	row, err := resolveReceipt(ctx, q, sessionID, clientOpID)
	if isNoRows(err) {
		return fail(refuse(RefusalNotFound, "", "", 0))
	}
	if err != nil {
		return fail(err)
	}
	if row.Outcome != string(OutcomeAccepted) {
		// Already consumed or released: the receipt is the settled answer.
		res, serr := s.settle(ctx, q, row)
		return settleReplay(tx, res, serr)
	}
	intentRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: sessionID, ID: row.ItemID})
	if isNoRows(err) {
		return fail(refuse(RefusalNotFound, "", row.ItemID, 0))
	}
	if err != nil {
		return fail(err)
	}
	payload, err := unmarshalPayload(intentRow.PayloadJson)
	if err != nil {
		return fail(err)
	}
	if payload.Inject == nil {
		res, serr := s.settle(ctx, q, row) // taken meanwhile: the receipt answers
		return settleReplay(tx, res, serr)
	}
	// Marker strip: the retained draft (text + descriptors) stays for
	// recovery; the token marker never survives into history.
	payload.Inject = nil
	cleaned, err := marshalPayload(payload)
	if err != nil {
		return fail(err)
	}
	now := s.now()
	n, err := q.ReleaseWebQueueInjectIntent(ctx, db.ReleaseWebQueueInjectIntentParams{
		LastError:   sql.NullString{String: ReasonGenerationGone, Valid: true},
		PayloadJson: cleaned,
		UpdatedAt:   now,
		SessionID:   sessionID,
		ID:          row.ItemID,
	})
	if err != nil {
		return fail(err)
	}
	if n == 0 {
		// Lost the race to the consumer: answer from the receipt.
		res, serr := s.settle(ctx, q, row)
		return settleReplay(tx, res, serr)
	}
	// Release-restore (plan 2.3b step 1): the reserved items return to
	// their prior pending states and the reservation retires.
	if _, err := q.UnfreezeWebQueueExecution(ctx, db.UnfreezeWebQueueExecutionParams{
		UpdatedAt:    now,
		SessionID:    sessionID,
		ExecutionID:  sql.NullString{String: row.ItemID, Valid: true},
		AttemptFence: sql.NullInt64{Int64: interruptIntentFence, Valid: true},
	}); err != nil {
		return fail(err)
	}
	if _, err := q.SetWebQueueOpsOutcomeForInjectItem(ctx, db.SetWebQueueOpsOutcomeForInjectItemParams{
		Outcome:   string(OutcomeExpired),
		SettledAt: now,
		SessionID: sessionID,
		ItemID:    row.ItemID,
	}); err != nil {
		return fail(err)
	}
	res, err := s.readResult(ctx, q, sessionID, row.ItemID, clientOpID, OutcomeExpired, row.OpDigest, now)
	if err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return Result{}, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// PendingInjectIntents lists the session's unconsumed inject intents,
// oldest first (the drain's read half; the fence is decided per intent
// inside ConsumeInject against the caller's issued token).
func (e *Executor) PendingInjectIntents(ctx context.Context, sessionID string) ([]db.WebQueueItem, error) {
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("queue inject handles: %w", err)
	}
	defer release()
	return db.New(h).ListWebQueuePendingInjectIntents(ctx, sessionID)
}

// reasonInjectUnknown is the executing-intent abandonment reason (plan
// 2.3b step 4): the send outcome is unknown — the token died between the
// consume and the post-send confirmation — so the intent settles
// uncertain and never auto-replays.
const reasonInjectUnknown = "inject_outcome_unknown"

// ConsumeInject is the fenced consume (plan 2.3b step 2): ONE transaction
// consumes the intent (guarded write onto the possibly-started EXECUTING
// marker — the payload marker survives, the send outcome is still
// ambiguous), folds the reserved refs to canceled, and inserts the
// deterministic transcript row (WebUserMessageID(intentID)) carrying the
// retained draft (refs-first text, then the draft — the payload order)
// with its committed blob bytes as binary parts. current is the bridge's
// ISSUED token for the session (target and pointer read atomically); live
// is the caller's final RAM predicate — consulted INSIDE the transaction
// immediately before the guarded write — answering whether the intent's
// token is still the live issued generation token (the drain never
// commits against a generation that died between listing and write). An
// intent token that fails either check is ErrWebInjectFenced — the intent
// stays for the release path, the turn proceeds without it. The receipt
// stays accepted: only the caller's post-send ConfirmInject settles it
// dispatched. The caller splices the returned row through the
// stepSplices/carriedSplices machinery; a duplicate consume attempt is
// ErrWebInjectIntentGone.
func (e *Executor) ConsumeInject(ctx context.Context, sessionID, intentID string, current ActiveTarget, live func(string) bool) (message.Message, error) {
	if e.messages == nil {
		return message.Message{}, errors.New("queue inject: message store not wired")
	}
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return message.Message{}, fmt.Errorf("queue inject handles: %w", err)
	}
	defer release()
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return message.Message{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)
	intentRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: sessionID, ID: intentID})
	if isNoRows(err) {
		return message.Message{}, ErrWebInjectIntentGone
	}
	if err != nil {
		return message.Message{}, err
	}
	payload, err := unmarshalPayload(intentRow.PayloadJson)
	if err != nil {
		return message.Message{}, err
	}
	if payload.Inject == nil {
		return message.Message{}, ErrWebInjectIntentGone
	}
	// The fences (plan 2.3a: staleness is detectable only by the exact
	// match, never best-effort): the intent's token must equal the
	// currently ISSUED token passed by the drain AND still answer live to
	// the caller's RAM predicate inside this transaction — the exact
	// string equality covers the rotating boot scope, the epoch and the
	// generation at once, and the in-transaction live check closes the
	// race between the drain's listing and this write.
	if payload.Inject.TargetToken != current.String() || (live != nil && !live(payload.Inject.TargetToken)) {
		return message.Message{}, ErrWebInjectFenced
	}
	// The payload is deliberately left UNTOUCHED: the executing intent is
	// ambiguous until ConfirmInject, and reconciliation needs the marker's
	// token to classify it (plan 2.3b step 3/4).
	now := e.clock().Unix()
	n, err := q.ConsumeWebQueueInjectIntent(ctx, db.ConsumeWebQueueInjectIntentParams{
		UpdatedAt: now,
		SessionID: sessionID,
		ID:        intentID,
	})
	if err != nil {
		return message.Message{}, err
	}
	if n == 0 {
		return message.Message{}, ErrWebInjectIntentGone
	}
	// The reserved refs fold into the inject as canceled history; their
	// reservation identity retires with the consume (plan 3.1).
	if _, err := q.FoldWebQueueReservedItems(ctx, db.FoldWebQueueReservedItemsParams{
		UpdatedAt:    now,
		SessionID:    sessionID,
		ExecutionID:  sql.NullString{String: intentID, Valid: true},
		AttemptFence: sql.NullInt64{Int64: interruptIntentFence, Valid: true},
	}); err != nil {
		return message.Message{}, err
	}
	// The receipt deliberately stays accepted: dispatch is settled only by
	// the caller's post-send ConfirmInject (plan 2.3b step 2 tail).
	parts := []message.ContentPart{message.TextContent{Text: payload.Content}}
	for _, desc := range payload.Attachments {
		blob, err := q.GetWebQueueBlob(ctx, db.GetWebQueueBlobParams{
			SessionID: sessionID, Sha256: desc.SHA256,
		})
		if err != nil {
			return message.Message{}, fmt.Errorf("queue inject attachment blob %s: %w", desc.SHA256, err)
		}
		parts = append(parts, message.BinaryContent{
			MIMEType: desc.MimeType,
			Data:     blob.Bytes,
		})
	}
	id := WebUserMessageID(intentID)
	msg, err := message.OnHandles(e.messages, h, h).CreateTx(ctx, tx, sessionID, message.CreateMessageParams{
		Role:       message.User,
		Parts:      parts,
		Origin:     message.OriginWeb,
		ProvidedID: id,
	})
	if err != nil {
		return message.Message{}, fmt.Errorf("queue inject transcript row: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return message.Message{}, fmt.Errorf("commit: %w", err)
	}
	// Post-commit publish step (plan 3.1); CreateTx deliberately does not
	// publish.
	e.messages.PublishCreated(msg)
	return msg, nil
}

// ConfirmInject is the post-send confirmation (plan 2.3b step 2 tail):
// after the spliced transcript row was actually sent to the model, the
// executing inject intent settles done WITH its execution outcome, its
// payload marker stripped (history hygiene), and the still-accepted
// receipt settles dispatched. intentID is the raw item id (never the
// transcript row id). Benign races: a lost guarded write (a reconciliation
// already settled the intent uncertain, or a concurrent confirm won)
// answers typed, never dispatches twice; an already-confirmed intent is a
// no-op success.
func (e *Executor) ConfirmInject(ctx context.Context, sessionID, intentID string) error {
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("queue inject confirm handles: %w", err)
	}
	defer release()
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)
	intentRow, err := q.GetWebQueueItem(ctx, db.GetWebQueueItemParams{SessionID: sessionID, ID: intentID})
	if isNoRows(err) {
		return ErrWebInjectIntentGone
	}
	if err != nil {
		return err
	}
	if intentRow.State == StateDone {
		// Already confirmed (a retried publish or a concurrent confirm):
		// the durable answer is done — nothing to settle.
		return nil
	}
	payload, err := unmarshalPayload(intentRow.PayloadJson)
	if err != nil {
		return err
	}
	if payload.Inject == nil {
		return ErrWebInjectIntentGone // released or settled uncertain meanwhile
	}
	// Marker strip: the retained draft (text + descriptors) stays for
	// history; the token marker never survives into it.
	payload.Inject = nil
	cleaned, err := marshalPayload(payload)
	if err != nil {
		return err
	}
	now := e.clock().Unix()
	n, err := q.ConfirmWebQueueInjectIntent(ctx, db.ConfirmWebQueueInjectIntentParams{
		PayloadJson: cleaned,
		UpdatedAt:   now,
		SessionID:   sessionID,
		ID:          intentID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		// Lost the guarded write: a reconciliation settled the intent
		// uncertain (its token died mid-send), or another confirm won.
		// Never dispatch on top of a settled outcome.
		return refuse(RefusalConflict, ReasonFrozen, intentID, intentRow.Revision)
	}
	if _, err := q.SetWebQueueOpsOutcomeForInjectItem(ctx, db.SetWebQueueOpsOutcomeForInjectItemParams{
		Outcome:   string(OutcomeDispatched),
		SettledAt: now,
		SessionID: sessionID,
		ItemID:    intentID,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// ReconcileInjects is the branch-7 reconciliation for ONE owned session
// (plan 2.3b step 3/4), driven by the caller's RAM token predicate — there
// are NO deadlines, never a clock race against a live turn: live(token)
// answers whether the intent's wire token is still the session's live
// issued generation token. A leased intent whose token is no longer live
// (the generation advanced or the turn completed without a further
// PrepareStep) is released by a guarded write: the refs return to their
// prior pending states, the retained draft stays recoverable, the receipt
// settles expired{generation_gone}; no transcript row. An executing intent
// (consumed, awaiting its post-send confirmation) whose token is no longer
// live can never be confirmed: it settles UNCERTAIN with the marker
// stripped — the send outcome is unknown, it never auto-replays (plan
// 2.3b step 4). A live intent is skipped: races are benign, the guarded
// writes decide (a drain's consume or a confirm that lands between the
// listing and the write wins, the reconciler moves on). The generic
// plan-3.2 reconciliation never touches these rows: the intent carries no
// execution identity and its refs carry the reservation fence 0, both of
// which the generic scan skips. The caller holds the workspace-ownership
// predicate (plan 2.2/4.6).
func (e *Executor) ReconcileInjects(ctx context.Context, sessionID string, live func(string) bool) (int64, error) {
	h, release, err := e.handles(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("queue inject reconciliation handles: %w", err)
	}
	defer release()
	q := db.New(h)
	now := e.clock().Unix()
	rows, err := q.ListWebQueueInjectIntents(ctx, sessionID)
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
			if payload.Inject == nil {
				return false, nil // consumed or released since the listing
			}
			// The liveness predicate decides (plan 2.3a: staleness is the
			// exact RAM token answer, never a clock): a live token is
			// skipped — no deadline may race a live drain or a pending
			// post-send confirmation.
			if live != nil && live(payload.Inject.TargetToken) {
				return false, nil
			}
			// Marker strip: the retained draft (text + descriptors) stays
			// for recovery/retry; the token marker never survives into
			// history.
			payload.Inject = nil
			cleaned, err := marshalPayload(payload)
			if err != nil {
				return false, err
			}
			if intentRow.State == StateExecuting {
				// Executing abandonment (plan 2.3b step 4): the token died
				// between the consume and the post-send confirmation — the
				// send outcome is unknown. The guarded write settles the
				// intent uncertain (never auto-replayed); 0 rows means a
				// racing confirm or drain already moved it.
				n, err := tq.UncertainWebQueueInjectIntent(ctx, db.UncertainWebQueueInjectIntentParams{
					LastError:   sql.NullString{String: reasonInjectUnknown, Valid: true},
					PayloadJson: cleaned,
					UpdatedAt:   now,
					SessionID:   sessionID,
					ID:          candidate.ID,
				})
				if err != nil {
					return false, err
				}
				if n == 0 {
					return false, nil
				}
				if _, err := tq.SetWebQueueOpsOutcomeForInjectItem(ctx, db.SetWebQueueOpsOutcomeForInjectItemParams{
					Outcome:   string(OutcomeUncertain),
					SettledAt: now,
					SessionID: sessionID,
					ItemID:    candidate.ID,
				}); err != nil {
					return false, err
				}
				return true, nil
			}
			// Leased abandonment (plan 2.3b step 3): never consumed, the
			// generation gone — the guarded release decides; 0 rows means
			// a live drain's consume or an eager release won between the
			// listing and now.
			n, err := tq.ReleaseWebQueueInjectIntent(ctx, db.ReleaseWebQueueInjectIntentParams{
				LastError:   sql.NullString{String: ReasonGenerationGone, Valid: true},
				PayloadJson: cleaned,
				UpdatedAt:   now,
				SessionID:   sessionID,
				ID:          candidate.ID,
			})
			if err != nil {
				return false, err
			}
			if n == 0 {
				return false, nil
			}
			if _, err := tq.UnfreezeWebQueueExecution(ctx, db.UnfreezeWebQueueExecutionParams{
				UpdatedAt:    now,
				SessionID:    sessionID,
				ExecutionID:  sql.NullString{String: candidate.ID, Valid: true},
				AttemptFence: sql.NullInt64{Int64: interruptIntentFence, Valid: true},
			}); err != nil {
				return false, err
			}
			if _, err := tq.SetWebQueueOpsOutcomeForInjectItem(ctx, db.SetWebQueueOpsOutcomeForInjectItemParams{
				Outcome:   string(OutcomeExpired),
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
