package queueplan

// Branch 6 CI regression for the targeted interrupt (docs/plans/
// 2026-12-26-web-server-queue-plan.md sec.2.3a/2.3b, sec.3.1, sec.5.3,
// sec.6). Durable half: the nonrunnable priority intent, the Phase
// P-shaped reservation, confirm/expire outcomes (including replays), the
// dispatcher's oldest-priority-alone admission, the fence-zero reservation
// vs the generic reconcile, and the crash reconciliation. The exact-token
// CAS is the queuewire bridge (tokenbridge_test.go); the opaque token
// contract is plan-2.3a, tested below. No pump runs: promotion is driven
// directly (bypassing runInternal), the wire flag is restored via
// t.Cleanup, and the fixture clock is fixed — every gate is deterministic.
// Each test names ONE specific compiling one-line production edit whose
// only effect is to break that test's assertions.

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// interruptFixture migrates one database, seeds one session and returns
// the store, an executor and a dispatcher over the same handle, the
// session id, and a mutable deterministic clock shared by BOTH — tests
// advance it, never sleep. Two "processes" are proven by building a
// second Store over the SAME handle (interruptFixtureSecondStore).
func interruptFixture(t *testing.T) (*Store, *Executor, *Dispatcher, *sql.DB, string, *queueClock) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "interrupt.db")
	conn := openQueueWriter(t, path)
	sessionID := "sess-interrupt"
	seedQueueSession(t, conn, sessionID)
	clk := newQueueClock()
	clock := func() time.Time { return clk.now }
	store := NewStoreWithClock(DefaultQuota(), clock)
	executor := NewExecutor(store, dispatchHandles(conn), nil, nil, WithClock(clock))
	dispatcher := NewDispatcher(store, dispatchHandles(conn), nil, nil)
	return store, executor, dispatcher, conn, sessionID, clk
}

// interruptFixtureSecondStore is a second "process" store over the SAME
// database handle (same shared clock — deterministic, no timing).
func interruptFixtureSecondStore(conn *sql.DB, clk *queueClock) *Store {
	return NewStoreWithClock(DefaultQuota(), func() time.Time { return clk.now })
}

// interruptSeedItem admits one pending item and returns its id and
// revision (the interrupt's reservation target).
func interruptSeedItem(t *testing.T, s *Store, conn *sql.DB, sessionID, clientOpID, content string) (string, int64) {
	t.Helper()
	res, err := s.Admit(t.Context(), conn, Admit{SessionID: sessionID, ClientOpID: clientOpID, Content: content})
	require.NoError(t, err)
	return res.Item.ID, res.Item.Revision
}

// interruptSend records a priority intent over one reserved ref with the
// opaque token "boot-A:5:7" (the plan-2.3a wire form).
func interruptSend(t *testing.T, s *Store, conn *sql.DB, sessionID, clientOpID, itemID string, revision int64) Result {
	t.Helper()
	res, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  clientOpID,
		Mode:        "interrupt",
		TargetToken: "boot-A:5:7",
		Refs:        []ItemRef{{ItemID: itemID, ExpectRevision: revision}},
	})
	require.NoError(t, err)
	return res
}

// interruptBlob reads one blob row's state and committed item id.
func interruptBlob(t *testing.T, conn *sql.DB, sessionID, sha string) (state, committedItemID string) {
	t.Helper()
	var item sql.NullString
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT state, committed_item_id FROM web_queue_blobs WHERE session_id = ? AND sha256 = ?`, sessionID, sha).
		Scan(&state, &item))
	return state, item.String
}

// interruptRow reads one web_queue_items row's durable fields.
func interruptRow(t *testing.T, conn *sql.DB, itemID string) (state, executionID, payload, lastError string, fence int64) {
	t.Helper()
	var exec, last sql.NullString
	var fenceN sql.NullInt64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT state, execution_id, payload_json, last_error, attempt_fence FROM web_queue_items WHERE id = ?`, itemID).
		Scan(&state, &exec, &payload, &last, &fenceN))
	return state, exec.String, payload, last.String, fenceN.Int64
}

// interruptReceipt reads one web_queue_ops outcome.
func interruptReceipt(t *testing.T, conn *sql.DB, sessionID, clientOpID string) string {
	t.Helper()
	var outcome string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT outcome FROM web_queue_ops WHERE session_id = ? AND client_op_id = ?`, sessionID, clientOpID).
		Scan(&outcome))
	return outcome
}

// TestInterruptReservationIsTheFreezeCAS.
// MUTATION: in priority_intent.go Interrupt's reservation CAS change
// `Revision: ref.ExpectRevision,` to `Revision: ref.ExpectRevision + 1,`
// (compiles) — every CAS misses, Interrupt refuses, require.No0Error on
// interruptSend fails and no row is reserved.
func TestInterruptReservationIsTheFreezeCAS(t *testing.T) {
	s, _, _, conn, sessionID, _ := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")

	res := interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)
	require.Equal(t, OutcomeAccepted, res.Receipt.Outcome)
	// The intent row: leased (never promoted while unconfirmed), no
	// execution identity, the opaque token in the payload marker only.
	require.Equal(t, StateLeased, res.Item.State)
	require.Empty(t, res.Item.ExecutionID)
	require.NotNil(t, res.Item.Payload.Interrupt)
	require.Equal(t, "boot-A:5:7", res.Item.Payload.Interrupt.TargetToken)
	// The reserved ref: frozen by the SAME pending -> leased freeze CAS as
	// Phase P, reservation identity = the intent id, fence 0 (a
	// reservation, never a promoted execution).
	state, executionID, _, _, fence := interruptRow(t, conn, itemID)
	require.Equal(t, StateLeased, state)
	require.Equal(t, res.Item.ID, executionID)
	require.Equal(t, int64(0), fence)
}

// TestInterruptWithoutTokenRefused.
// MUTATION: in priority_intent.go Interrupt change
// `if op.TargetToken == "" {` to `if false && op.TargetToken == "" {`
// (compiles) — a token-less active-mode send is admitted, so
// require.True(ok) on the typed refusal fails.
func TestInterruptWithoutTokenRefused(t *testing.T) {
	s, _, _, conn, sessionID, _ := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")

	_, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:  sessionID,
		ClientOpID: "op-notoken",
		Mode:       "interrupt",
		Refs:       []ItemRef{{ItemID: itemID, ExpectRevision: revision}},
	})
	ref, ok := RefusalOf(err)
	require.True(t, ok, "a token-less interrupt is a typed refusal")
	require.Equal(t, RefusalInvalid, ref.Code)
	require.Equal(t, ReasonTokenRequired, ref.Reason)
	state, _, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StatePending, state)
}

// TestInterruptReplayDigestMismatch.
// MUTATION: in priority_intent.go Interrupt's replay branch change
// `if row.OpDigest != digest {` to `if row.OpDigest == digest {`
// (compiles) — the different-token replay settles from its receipt
// instead of refusing, so require.True(ok) on failed{op_mismatch} fails.
func TestInterruptReplayDigestMismatch(t *testing.T) {
	s, _, _, conn, sessionID, _ := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)

	_, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-int",
		Mode:        "interrupt",
		TargetToken: "boot-A:9:9", // same op id, different payload
		Refs:        []ItemRef{{ItemID: itemID, ExpectRevision: revision}},
	})
	ref, ok := RefusalOf(err)
	require.True(t, ok)
	require.Equal(t, RefusalOpMismatch, ref.Code)
	require.Equal(t, ReasonDigestMismatch, ref.Reason)
}

// TestInterruptReplayIsFreshFalseAndKeepsExpiredReason.
// MUTATION: in priority_intent.go Interrupt change `res.Fresh = true` to
// `res.Fresh = false` (compiles) — the FRESH intent reports a replay, so
// require.True(fresh.Fresh) fails; and the same flip makes the handler
// skip the signal for new intents (the replay contract this test pins).
func TestInterruptReplayIsFreshFalseAndKeepsExpiredReason(t *testing.T) {
	s, _, _, conn, sessionID, _ := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	fresh := interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)
	require.True(t, fresh.Fresh, "a committed intent is a fresh result")

	expired, err := s.ExpireInterrupt(t.Context(), conn, sessionID, "op-int")
	require.NoError(t, err)
	require.Equal(t, OutcomeExpired, expired.Receipt.Outcome)
	require.Equal(t, ReasonGenerationGone, expired.Item.LastError)

	// Replay of the expired op (identical payload): settled from the
	// receipt, never fresh, the typed reason survives on the wire-visible
	// item.
	replay, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-int",
		Mode:        "interrupt",
		TargetToken: "boot-A:5:7",
		Refs:        []ItemRef{{ItemID: itemID, ExpectRevision: revision}},
	})
	require.NoError(t, err)
	require.False(t, replay.Fresh, "a replay must bypass the signal")
	require.Equal(t, OutcomeExpired, replay.Receipt.Outcome)
	require.Equal(t, ReasonGenerationGone, replay.Item.LastError)
	// The ref stays released exactly once (no second unfreeze side effect).
	state, _, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StatePending, state)
}

// TestInterruptStaleTokenReleasesReservation.
// MUTATION: in priority_intent.go ExpireInterrupt change the release
// call's `AttemptFence: sql.NullInt64{Int64: interruptIntentFence,
// Valid: true},` to `AttemptFence: sql.NullInt64{Int64: 1, Valid: true},`
// (compiles) — the unfreeze CAS misses (the reservation fence is 0), the
// ref stays leased, and require.Equal(StatePending, ...) fails.
func TestInterruptStaleTokenReleasesReservation(t *testing.T) {
	s, _, _, conn, sessionID, _ := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	res := interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)

	expired, err := s.ExpireInterrupt(t.Context(), conn, sessionID, "op-int")
	require.NoError(t, err)
	require.Equal(t, OutcomeExpired, expired.Receipt.Outcome)
	// Items kept: the ref is back to pending — the reservation CAS and the
	// release each bumped the revision once, so it sits at revision+2.
	state, executionID, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StatePending, state)
	require.Empty(t, executionID)
	intentState, _, _, intentError, _ := interruptRow(t, conn, res.Item.ID)
	require.Equal(t, StateCanceled, intentState)
	require.Equal(t, ReasonGenerationGone, intentError)
	require.Equal(t, "expired", interruptReceipt(t, conn, sessionID, "op-int"))
	edited, err := s.Edit(t.Context(), conn, Edit{SessionID: sessionID, ClientOpID: "op-edit", ItemID: itemID, ExpectRevision: revision + 2, Content: "edited"})
	require.NoError(t, err)
	require.Equal(t, "edited", edited.Item.Payload.Content)
}

// TestInterruptConfirmMakesIntentRunnableAlone.
// MUTATION: in priority_intent.go ConfirmInterrupt change
// `payload.Priority = true` to `payload.Priority = false` (compiles) —
// the confirmed intent loses its durable priority marker, so the
// dispatcher falls back to the normal ready prefix and admits the later
// normal item alongside it: prom.Priority flips false and ItemIDs grows
// to two, breaking both assertions.
func TestInterruptConfirmMakesIntentRunnableAlone(t *testing.T) {
	enableWire(t)
	s, _, d, conn, sessionID, _ := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	res := interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)
	// A LATER normal pending item: priority must beat it, alone.
	_, _ = interruptSeedItem(t, s, conn, sessionID, "op-later", "normal work")

	confirmed, err := s.ConfirmInterrupt(t.Context(), conn, sessionID, "op-int")
	require.NoError(t, err)
	require.Equal(t, OutcomeDispatched, confirmed.Receipt.Outcome)
	// The intent: pending with the durable priority marker (survives
	// restarts), token marker gone, content exactly the user's fold.
	state, _, payload, _, _ := interruptRow(t, conn, res.Item.ID)
	require.Equal(t, StatePending, state)
	parsed, err := unmarshalPayload(payload)
	require.NoError(t, err)
	require.Nil(t, parsed.Interrupt)
	require.True(t, parsed.Priority)
	require.Contains(t, parsed.Content, "queued work")
	// The refs: the DECLARED canceled state (plan 1.1, no new state).
	refState, _, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StateCanceled, refState)
	require.Equal(t, "dispatched", interruptReceipt(t, conn, sessionID, "op-int"))
	// The confirmed job is admitted ALONE, ahead of the older-prefix
	// normal item, as a fresh execution identity (plan 2.3b step 4).
	prom, promoted, err := d.Promote(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.True(t, prom.Priority)
	require.Equal(t, []string{res.Item.ID}, prom.ItemIDs)
	require.NotEqual(t, res.Item.ID, prom.ExecutionID)
	require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))
}

// TestConfirmReplayProceedsAndSettlesOnce.
// MUTATION: in priority_intent.go ConfirmInterrupt change
// `if !proceed {` to `if proceed {` (compiles; proceed stays used) — a
// FRESH intent settles from the just-created accepted receipt instead of
// confirming, so the first ConfirmInterrupt returns OutcomeAccepted and
// require.Equal(OutcomeDispatched, ...) fails.
func TestConfirmReplayProceedsAndSettlesOnce(t *testing.T) {
	s, _, _, conn, sessionID, _ := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)

	// First confirm commits; the replay of the (now dispatched) receipt
	// settles from it without touching rows again.
	first, err := s.ConfirmInterrupt(t.Context(), conn, sessionID, "op-int")
	require.NoError(t, err)
	require.Equal(t, OutcomeDispatched, first.Receipt.Outcome)
	second, err := s.ConfirmInterrupt(t.Context(), conn, sessionID, "op-int")
	require.NoError(t, err)
	require.Equal(t, OutcomeDispatched, second.Receipt.Outcome)
	state, _, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StateCanceled, state)
	require.Equal(t, "dispatched", interruptReceipt(t, conn, sessionID, "op-int"))
}

// TestInterruptCrashReconcilesAbandonedNeverRuns.
// MUTATION: in priority_intent.go ReconcileIntents change
// `Outcome:   string(OutcomeUncertain),` to
// `Outcome:   string(OutcomeDispatched),` (compiles) — the reconciled
// receipt claims dispatched, so require.Equal("uncertain", ...) fails.
func TestInterruptCrashReconcilesAbandonedNeverRuns(t *testing.T) {
	enableWire(t)
	s, e, d, conn, sessionID, clk := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	res := interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)
	// The sender crashed before its claim: the deadline passes.
	clk.now = clk.now.Add(time.Duration(intentReservationGraceSeconds+1) * time.Second)

	n, err := e.ReconcileIntents(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	// The reserved ref: uncertain, never auto-retried (plan 2.3b step 3).
	refState, refExec, _, refError, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StateUncertain, refState)
	require.Empty(t, refExec)
	require.Equal(t, "interrupt_outcome_unknown", refError)
	// The aggregate: retryable UNCERTAIN, marker stripped, draft kept.
	intentState, _, payload, intentError, _ := interruptRow(t, conn, res.Item.ID)
	require.Equal(t, StateUncertain, intentState)
	require.Equal(t, "interrupt_outcome_unknown", intentError)
	parsed, err := unmarshalPayload(payload)
	require.NoError(t, err)
	require.Nil(t, parsed.Interrupt)
	require.Contains(t, parsed.Content, "queued work")
	require.Equal(t, "uncertain", interruptReceipt(t, conn, sessionID, "op-int"))
	// The dispatcher admits NOTHING (no pump row): it never auto-runs.
	_, _, err = d.Promote(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(0), pumpRowCount(t, conn, sessionID))
}

// TestReconcileAbandonedAggregateKeepsDraftAndBlobsForRetry.
// MUTATION: in priority_intent.go ReconcileIntents change
// `payload.Interrupt = nil` to `payload.Priority = true` (compiles) —
// the intent marker survives into the reconciled payload, so
// queue_retry copies it into the new item and require.Nil fails (and the
// retry aggregate would carry a dead token forever).
func TestReconcileAbandonedAggregateKeepsDraftAndBlobsForRetry(t *testing.T) {
	s, e, _, conn, sessionID, clk := interruptFixture(t)
	att := []Attachment{{FileName: "note.txt", MimeType: "text/plain", Data: []byte("hello")}}
	res, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-int",
		Mode:        "interrupt",
		TargetToken: "boot-A:5:7",
		Draft:       Draft{Content: "draft text", Attachments: att},
	})
	require.NoError(t, err)
	require.Equal(t, 1, len(res.Item.Payload.Attachments))
	sha := res.Item.Payload.Attachments[0].SHA256
	clk.now = clk.now.Add(time.Duration(intentReservationGraceSeconds+1) * time.Second)

	_, err = e.ReconcileIntents(t.Context(), sessionID)
	require.NoError(t, err)
	// The committed blob survives GC eligibility: the uncertain item
	// still references it (GC only collects canceled items' blobs).
	blobState, blobItem := interruptBlob(t, conn, sessionID, sha)
	require.Equal(t, "committed", blobState)
	require.Equal(t, res.Item.ID, blobItem)

	// queue_retry on the uncertain aggregate: fresh identity, same
	// content + descriptors, NO interrupt marker.
	state, _, _, _, _ := interruptRow(t, conn, res.Item.ID)
	require.Equal(t, StateUncertain, state)
	retried, err := s.Retry(t.Context(), conn, Retry{
		SessionID:      sessionID,
		ClientOpID:     "op-retry",
		ItemID:         res.Item.ID,
		ExpectRevision: 2, // insert + abandon each bumped once
	})
	require.NoError(t, err)
	require.Equal(t, StatePending, retried.Item.State)
	require.Equal(t, "draft text", retried.Item.Payload.Content)
	require.Equal(t, sha, retried.Item.Payload.Attachments[0].SHA256)
	require.Nil(t, retried.Item.Payload.Interrupt)
	require.Empty(t, retried.Item.ExecutionID)
}

// TestCrossProcessReconcileDeadlineAndClaim proves the plan-2.3b
// cross-process contract over ONE database with TWO stores: the listing
// store never wins against a live sender. Deterministic — the shared
// clock is advanced, never slept, and no claim transaction is held open
// across another writer (the durable exclusion is the deadline the claim
// re-arms, not lock wait ordering).
// MUTATION (a): in priority_intent.go ReconcileIntents change
// `deadline := now - intentReservationGraceSeconds` to
// `deadline := now` (compiles) — a fresh intent is immediately
// abandonable, so step (1)'s require.Equal(int64(0), n) fails.
// MUTATION (b): in priority_intent.go ClaimInterrupt change the claim's
// `UpdatedAt: now,` to `UpdatedAt: 0,` (compiles) — the claim no longer
// re-arms the deadline, so step (2)'s reconcile abandons the claimed
// intent behind the sender's back and require.Equal(int64(0), n) fails.
func TestCrossProcessReconcileDeadlineAndClaim(t *testing.T) {
	s, e, _, conn, sessionID, clk := interruptFixture(t)
	b := interruptFixtureSecondStore(conn, clk)
	var path string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path))
	other := openQueueWriter(t, path)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)

	// (1) The other process lists BEFORE the deadline: nothing to abandon.
	clk.now = clk.now.Add(29 * time.Second)
	n, err := e.ReconcileIntents(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(0), n)
	state, _, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StateLeased, state, "a fresh intent is not abandoned")

	// (2) The sender claims (re-arming the durable deadline), time passes
	// BEYOND the original grace, and the other process still wins nothing.
	claim, settled, err := b.ClaimInterrupt(t.Context(), other, sessionID, "op-int")
	require.NoError(t, err)
	require.NotNil(t, claim, "a fresh accepted intent is claimable")
	require.Empty(t, settled.Receipt.Outcome, "a claimable intent is not settled")
	clk.now = clk.now.Add(6 * time.Second)
	n, err = e.ReconcileIntents(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(0), n)
	state, _, _, _, _ = interruptRow(t, conn, itemID)
	require.Equal(t, StateLeased, state, "a claimed intent is not abandoned")

	// (3) Stale reconcile AFTER promotion: the settled (pending,
	// marker-swapped) intent matches no predicate.
	confirmed, err := claim.Confirm(t.Context())
	require.NoError(t, err)
	require.Equal(t, OutcomeDispatched, confirmed.Receipt.Outcome)
	n, err = e.ReconcileIntents(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(0), n)
	intentState, _, payload, _, _ := interruptRow(t, conn, confirmed.Item.ID)
	require.Equal(t, StatePending, intentState)
	parsed, err := unmarshalPayload(payload)
	require.NoError(t, err)
	require.Nil(t, parsed.Interrupt)
	require.True(t, parsed.Priority)
}

// TestDelayedSenderNeverSignalsAfterReconcileWins.
// MUTATION: in priority_intent.go ClaimInterrupt change
// `if row.Outcome != string(OutcomeAccepted) {` to
// `if false && row.Outcome != string(OutcomeAccepted) {` (compiles) —
// the settled (uncertain) receipt is treated as still-live, so the
// delayed sender gets a nil settled result path and the
// require.Nil(claim)/uncertain-receipt assertions fail.
func TestDelayedSenderNeverSignalsAfterReconcileWins(t *testing.T) {
	s, e, _, conn, sessionID, clk := interruptFixture(t)
	b := interruptFixtureSecondStore(conn, clk)
	// Draft-only intent (no refs): one aggregate, nothing reserved.
	_, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-int",
		Mode:        "interrupt",
		TargetToken: "boot-A:5:7",
		Draft:       Draft{Content: "solo"},
	})
	require.NoError(t, err)
	// The sender stalls past the grace; the other process reconciles.
	clk.now = clk.now.Add(time.Duration(intentReservationGraceSeconds+1) * time.Second)
	n, err := e.ReconcileIntents(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	claim, settled, err := b.ClaimInterrupt(t.Context(), conn, sessionID, "op-int")
	require.NoError(t, err)
	require.Nil(t, claim, "a reconciled intent is not claimable — the sender must not signal")
	require.Equal(t, OutcomeUncertain, settled.Receipt.Outcome)
}

// TestInterruptPendingQuotaCountsReservationOnce.
// MUTATION: in priority_intent.go Interrupt change
// `projected := pending - int64(len(op.Refs)) + 1` to
// `projected := pending + int64(len(op.Refs)) + 1` (compiles) — the
// reserved slots are no longer credited, so the with-ref interrupt at the
// cap is refused pending_cap and require.NoError fails.
func TestInterruptPendingQuotaCountsReservationOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.db")
	conn := openQueueWriter(t, path)
	sessionID := "sess-quota"
	seedQueueSession(t, conn, sessionID)
	clk := newQueueClock()
	clock := func() time.Time { return clk.now }
	s := NewStoreWithClock(Quota{PendingItems: 1}, clock)

	// Fill the cap with one pending item.
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")

	// A draft-only interrupt at the cap is refused: it would add a second
	// future pending row.
	_, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-draft",
		Mode:        "interrupt",
		TargetToken: "boot-A:5:7",
		Draft:       Draft{Content: "solo"},
	})
	ref, ok := RefusalOf(err)
	require.True(t, ok)
	require.Equal(t, RefusalQuota, ref.Code)
	require.Equal(t, ReasonPendingCap, ref.Reason)

	// An interrupt reserving the pending item is allowed: its slot is
	// credited and the intent adds exactly one — the cap holds.
	res, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-int",
		Mode:        "interrupt",
		TargetToken: "boot-A:5:7",
		Refs:        []ItemRef{{ItemID: itemID, ExpectRevision: revision}},
	})
	require.NoError(t, err)
	require.True(t, res.Fresh)
	// The reserved slot stays taken: expiry would hand it back.
	// MUTATION: dropping the fence-0 term from CountWebQueuePendingItems
	// admits this and the cap is exceeded on expiry.
	_, err = s.Admit(t.Context(), conn, Admit{SessionID: sessionID, ClientOpID: "op-late", Content: "late"})
	ref, ok = RefusalOf(err)
	require.True(t, ok)
	require.Equal(t, ReasonPendingCap, ref.Reason)
	confirmed, err := s.ConfirmInterrupt(t.Context(), conn, sessionID, "op-int")
	require.NoError(t, err)
	require.Equal(t, OutcomeDispatched, confirmed.Receipt.Outcome)
	require.Equal(t, StateCanceled, func() string {
		st, _, _, _, _ := interruptRow(t, conn, itemID)
		return st
	}())
	var pending int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = 'pending'`, sessionID).Scan(&pending))
	require.Equal(t, int64(1), pending, "reserve -> confirm nets exactly one pending row")
}

// TestInterruptDraftOnlyIntentHoldsItsSlot.
// MUTATION: dropping the draft-only intent term from
// CountWebQueuePendingItems admits a second item past the cap.
func TestInterruptDraftOnlyIntentHoldsItsSlot(t *testing.T) {
	conn := openQueueWriter(t, filepath.Join(t.TempDir(), "draft-slot.db"))
	sessionID := "sess-draft-slot"
	seedQueueSession(t, conn, sessionID)
	s := NewStore(Quota{PendingItems: 1})

	_, err := s.Interrupt(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-draft",
		Mode:        "interrupt",
		TargetToken: "boot-A:5:7",
		Draft:       Draft{Content: "solo"},
	})
	require.NoError(t, err)
	_, err = s.Admit(t.Context(), conn, Admit{SessionID: sessionID, ClientOpID: "op-late", Content: "late"})
	ref, ok := RefusalOf(err)
	require.True(t, ok)
	require.Equal(t, ReasonPendingCap, ref.Reason)
}

// TestGenericReconcileSkipsFenceZeroReservations.
// MUTATION: in execution.go Reconcile change
// `if row.AttemptFence.Valid && fence == interruptIntentFence {` to
// `if false && row.AttemptFence.Valid && fence == interruptIntentFence {`
// (compiles) — the generic reconcile unfreezes the live reservation (its
// execution id/fence match UnfreezeWebQueueExecution), so the ref reads
// StatePending and require.Equal(StateLeased, ...) fails.
func TestGenericReconcileSkipsFenceZeroReservations(t *testing.T) {
	s, e, _, conn, sessionID, _ := interruptFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	interruptSend(t, s, conn, sessionID, "op-int", itemID, revision)

	_, err := e.Reconcile(t.Context(), sessionID)
	require.NoError(t, err)
	state, executionID, _, _, fence := interruptRow(t, conn, itemID)
	require.Equal(t, StateLeased, state, "the live reservation is not the reconcile's to unfreeze")
	require.NotEmpty(t, executionID)
	require.Equal(t, int64(0), fence)
}

// TestInterruptIdleRefusalIsTypedNotDowngraded.
// MUTATION: in tokenregistry.go ClassifyActiveTarget replace the
// `return TargetStale` inside `if !liveValid || live != presented {`
// with `return TargetCurrent` (compiles) — an idle or stale token
// classifies as current, so the first require.Equal(TargetStale, verdict)
// fails.
func TestInterruptIdleRefusalIsTypedNotDowngraded(t *testing.T) {
	// No live generation: the honest absence of plan 2.3a.
	verdict := ClassifyActiveTarget(ActiveTarget{}, false, ActiveTarget{BootID: "boot-A", Epoch: 5, Generation: 7}, true)
	require.Equal(t, TargetStale, verdict)
	// A parseable token from ANOTHER boot/epoch/generation is
	// deterministically stale — no magic cross-process delivery (2.3a).
	live := ActiveTarget{BootID: "boot-A", Epoch: 5, Generation: 7}
	require.Equal(t, TargetStale, ClassifyActiveTarget(live, true, ActiveTarget{BootID: "boot-B", Epoch: 5, Generation: 7}, true))
	require.Equal(t, TargetStale, ClassifyActiveTarget(live, true, ActiveTarget{BootID: "boot-A", Epoch: 6, Generation: 7}, true))
	require.Equal(t, TargetStale, ClassifyActiveTarget(live, true, ActiveTarget{BootID: "boot-A", Epoch: 5, Generation: 8}, true))
	// Exact match is the only current verdict.
	require.Equal(t, TargetCurrent, ClassifyActiveTarget(live, true, live, true))
	// A forged token is invalid, never best-effort.
	_, ok := ParseActiveTarget("boot-A:5")
	require.False(t, ok)
	_, ok = ParseActiveTarget("boot-A:x:7")
	require.False(t, ok)
	target, ok := ParseActiveTarget(live.String())
	require.True(t, ok)
	require.Equal(t, live, target)
}

// TestTokenRegistryBootScopedAndInvalidated.
// MUTATION: in tokenregistry.go Invalidate change
// `delete(r.live, sessionID)` to `_ = sessionID` (compiles) — the
// released session's token survives in the registry, so the final
// require.False(ok) fails.
func TestTokenRegistryBootScopedAndInvalidated(t *testing.T) {
	r := NewTokenRegistry("boot-A")
	require.Equal(t, "boot-A", r.BootID())
	_, ok := r.Get("sess")
	require.False(t, ok, "a fresh boot's registry is empty")
	target := ActiveTarget{BootID: "boot-A", Epoch: 5, Generation: 7}
	r.Publish("sess", target)
	got, ok := r.Get("sess")
	require.True(t, ok)
	require.Equal(t, target, got)
	r.Invalidate("sess")
	_, ok = r.Get("sess")
	require.False(t, ok)
}
