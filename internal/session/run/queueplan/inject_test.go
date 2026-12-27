package queueplan

// Branch 7 CI regression for the durable inject intent (docs/plans/
// 2026-12-26-web-server-queue-plan.md sec.2.3b, 3.1, 3.3, 5.3, 6): the atomic
// draft retain and reservation, the fenced consume, the post-send
// confirmation, the release-restore, and the reconciliation driven by the
// generation's liveness. The clock is fixed; no pump runs. Each test names a
// compiling one-line production edit that breaks it.

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// injectFixture is the interrupt fixture plus an executor over a REAL
// message service (the fenced consume inserts the transcript row) and the
// same mutable deterministic clock shared by store and executor — tests
// advance it, never sleep.
func injectFixture(t *testing.T) (*Store, *Executor, *Dispatcher, *sql.DB, string, *queueClock) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "inject.db")
	conn := openQueueWriter(t, path)
	sessionID := "sess-inject"
	seedQueueSession(t, conn, sessionID)
	clk := newQueueClock()
	clock := func() time.Time { return clk.now }
	store := NewStoreWithClock(DefaultQuota(), clock)
	executor := NewExecutor(store, dispatchHandles(conn), message.NewService(db.New(conn)), nil, WithClock(clock))
	dispatcher := NewDispatcher(store, dispatchHandles(conn), nil, nil)
	return store, executor, dispatcher, conn, sessionID, clk
}

// injectSend records an inject intent over one reserved ref with the
// opaque token "boot-A.1:3:7" (the plan-2.3a wire form, issued scope).
func injectSend(t *testing.T, s *Store, conn *sql.DB, sessionID, clientOpID string, refs []ItemRef, draft string) Result {
	t.Helper()
	res, err := s.Inject(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  clientOpID,
		Mode:        "inject",
		TargetToken: "boot-A.1:3:7",
		Refs:        refs,
		Draft:       Draft{Content: draft},
	})
	require.NoError(t, err)
	return res
}

// issuedToken is the fixture's live issued ActiveTarget for
// "boot-A.1:3:7" — the bridge would hold exactly this in its registry.
func issuedToken(t *testing.T) ActiveTarget {
	t.Helper()
	target, ok := ParseActiveTarget("boot-A.1:3:7")
	require.True(t, ok)
	return target
}

// transcriptRowCount counts the session's user transcript rows.
func transcriptRowCount(t *testing.T, conn *sql.DB, sessionID string) int {
	t.Helper()
	var n int
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user'`, sessionID).Scan(&n))
	return n
}

// TestInjectReservationRetainsDraftAndFreezesRefs.
// MUTATION: in inject.go injectSendMirror's reservation CAS change
// `Revision: ref.ExpectRevision,` to `Revision: ref.ExpectRevision + 1,`
// (compiles) — every CAS misses, the send is refused, require.No0Error on
// injectSend fails and no row is reserved.
func TestInjectReservationRetainsDraftAndFreezesRefs(t *testing.T) {
	s, _, _, conn, sessionID, _ := injectFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")

	res := injectSend(t, s, conn, sessionID, "op-inj", []ItemRef{{ItemID: itemID, ExpectRevision: revision}}, "fresh draft")
	require.Equal(t, OutcomeAccepted, res.Receipt.Outcome)
	require.True(t, res.Fresh, "a first send is fresh: the caller may arm the drain")
	// The intent row: leased (never promoted while unconsumed), no
	// execution identity, the opaque token in the payload marker only.
	require.Equal(t, StateLeased, res.Item.State)
	require.Empty(t, res.Item.ExecutionID)
	require.NotNil(t, res.Item.Payload.Inject)
	require.Equal(t, "boot-A.1:3:7", res.Item.Payload.Inject.TargetToken)
	// The draft is retained atomically (refs first, draft last).
	require.Contains(t, res.Item.Payload.Content, "queued work")
	require.Contains(t, res.Item.Payload.Content, "fresh draft")
	// The reserved ref: frozen by the SAME pending -> leased freeze CAS as
	// Phase P, reservation identity = the intent id, fence 0.
	state, executionID, _, _, fence := interruptRow(t, conn, itemID)
	require.Equal(t, StateLeased, state)
	require.Equal(t, res.Item.ID, executionID)
	require.Equal(t, int64(0), fence)
	// No transcript row exists at the reservation (plan 2.3b step 1: the
	// row appears only at the fenced consume).
	require.Equal(t, 0, transcriptRowCount(t, conn, sessionID))
	// The reservation is invisible to the dispatcher: nothing promotes.
	var promoted int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM session_run_queue WHERE session_id = ?`, sessionID).Scan(&promoted))
	require.Equal(t, int64(0), promoted, "an inject reservation never writes a pump row")
}

// TestInjectStaleTokenRefusedWithTypedInvalid.
// MUTATION: in inject.go injectSendMirror change
// `if op.TargetToken == "" {` to `if false && op.TargetToken == "" {`
// (compiles) — a token-less inject is admitted, so require.True(ok) on the
// typed refusal fails.
func TestInjectStaleTokenRefusedWithTypedInvalid(t *testing.T) {
	s, _, _, conn, sessionID, _ := injectFixture(t)
	_, err := s.Inject(t.Context(), conn, Send{
		SessionID:  sessionID,
		ClientOpID: "op-notoken",
		Mode:       "inject",
		Draft:      Draft{Content: "no token"},
	})
	ref, ok := RefusalOf(err)
	require.True(t, ok, "a token-less inject is a typed refusal")
	require.Equal(t, RefusalInvalid, ref.Code)
	require.Equal(t, ReasonTokenRequired, ref.Reason)
	// Nothing was written: no intent, no receipt.
	var items int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ?`, sessionID).Scan(&items))
	require.Equal(t, int64(0), items)
}

// TestInjectFrozenRefRefused.
// MUTATION: dropping the leased case from classifyFoldRef turns the typed
// refusal into an untyped reservation error.
func TestInjectFrozenRefRefused(t *testing.T) {
	s, _, _, conn, sessionID, _ := injectFixture(t)
	itemID, _ := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	// Freeze the ref manually (the Phase P CAS): an inject may not touch it.
	revision := s.injectPromoteForTest(t, conn, sessionID, itemID)

	_, err := s.Inject(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-frozen",
		Mode:        "inject",
		TargetToken: "boot-A.1:3:7",
		Refs:        []ItemRef{{ItemID: itemID, ExpectRevision: revision}},
	})
	ref, ok := RefusalOf(err)
	require.True(t, ok, "an inject over a leased ref is a typed refusal")
	require.Equal(t, RefusalConflict, ref.Code)
	require.Equal(t, ReasonFrozen, ref.Reason)
}

// TestInjectReplaySettlesFromReceiptNeverRearms.
// MUTATION: in inject.go injectSendMirror's replay branch change
// `if row.OpDigest != digest {` to `if false && row.OpDigest != digest {`
// (compiles) — a replay with a DIFFERENT payload settles as its original
// instead of op_mismatch, failing the refusal assertion.
func TestInjectReplaySettlesFromReceiptNeverRearms(t *testing.T) {
	s, exec, _, conn, sessionID, _ := injectFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")

	first := injectSend(t, s, conn, sessionID, "op-inj", []ItemRef{{ItemID: itemID, ExpectRevision: revision}}, "draft one")
	// Consume and confirm: the replay must answer from the settled receipt.
	_, err := exec.ConsumeInject(t.Context(), sessionID, first.Item.ID, issuedToken(t), nil)
	require.NoError(t, err)
	require.NoError(t, exec.ConfirmInject(t.Context(), sessionID, first.Item.ID))

	// Same op id, same payload: the replay settles dispatched from the
	// receipt, Fresh=false, no second item.
	same, err := s.Inject(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-inj",
		Mode:        "inject",
		TargetToken: "boot-A.1:3:7",
		Refs:        []ItemRef{{ItemID: itemID, ExpectRevision: revision}},
		Draft:       Draft{Content: "draft one"},
	})
	require.NoError(t, err)
	require.False(t, same.Fresh, "a replay must never re-arm the drain")
	require.Equal(t, OutcomeDispatched, same.Receipt.Outcome)
	// Same op id, DIFFERENT payload: op_mismatch, nothing changes.
	_, err = s.Inject(t.Context(), conn, Send{
		SessionID:   sessionID,
		ClientOpID:  "op-inj",
		Mode:        "inject",
		TargetToken: "boot-A.1:3:7",
		Refs:        []ItemRef{{ItemID: itemID, ExpectRevision: revision}},
		Draft:       Draft{Content: "a different draft"},
	})
	ref, ok := RefusalOf(err)
	require.True(t, ok)
	require.Equal(t, RefusalOpMismatch, ref.Code)
	require.Equal(t, ReasonDigestMismatch, ref.Reason)
}

// TestInjectConsumeThenConfirm: the consume writes the transcript row and
// leaves the outcome open; only the post-send confirmation dispatches it.
// MUTATION: settling the receipt dispatched inside ConsumeInject makes the
// pre-confirmation receipt assertion fail.
func TestInjectConsumeThenConfirm(t *testing.T) {
	s, exec, _, conn, sessionID, _ := injectFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	res := injectSend(t, s, conn, sessionID, "op-inj", []ItemRef{{ItemID: itemID, ExpectRevision: revision}}, "live draft")

	msg, err := exec.ConsumeInject(t.Context(), sessionID, res.Item.ID, issuedToken(t), nil)
	require.NoError(t, err)
	require.Equal(t, WebUserMessageID(res.Item.ID), msg.ID, "the transcript row id is the deterministic per-intent hash")
	state, _ := itemStateOf(t, conn, res.Item.ID)
	require.Equal(t, StateExecuting, state)
	require.Equal(t, "accepted", interruptReceipt(t, conn, sessionID, "op-inj"))
	refState, refExec, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StateCanceled, refState)
	require.Empty(t, refExec)
	require.Equal(t, 1, transcriptRowCount(t, conn, sessionID))
	var parts string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT parts FROM messages WHERE id = ?`, msg.ID).Scan(&parts))
	require.Contains(t, parts, "queued work")
	require.Contains(t, parts, "live draft")

	require.NoError(t, exec.ConfirmInject(t.Context(), sessionID, res.Item.ID))
	state, outcome := itemStateOf(t, conn, res.Item.ID)
	require.Equal(t, StateDone, state)
	require.Equal(t, "done", outcome)
	require.Equal(t, "dispatched", interruptReceipt(t, conn, sessionID, "op-inj"))
}

// TestInjectConsumeTwiceNeverDoubles.
// MUTATION: in inject.go ConsumeInject change `if n == 0 {` (the guarded
// consume miss) to `if false && n == 0 {` (compiles) — a lost consume is
// answered as success, so the sentinel assertion on the second consume
// fails.
func TestInjectConsumeTwiceNeverDoubles(t *testing.T) {
	s, exec, _, conn, sessionID, _ := injectFixture(t)
	res := injectSend(t, s, conn, sessionID, "op-inj", nil, "draft only")
	_, err := exec.ConsumeInject(t.Context(), sessionID, res.Item.ID, issuedToken(t), nil)
	require.NoError(t, err)
	_, err = exec.ConsumeInject(t.Context(), sessionID, res.Item.ID, issuedToken(t), nil)
	require.ErrorIs(t, err, ErrWebInjectIntentGone, "a second consume is the typed gone answer")
	require.Equal(t, 1, transcriptRowCount(t, conn, sessionID))
}

// TestInjectConsumeFencedStaleTokenNeverSplices.
// MUTATION: in inject.go ConsumeInject delete the fence compare (replace
// `if payload.Inject.TargetToken != current.String() {` with
// `if false {`, compiles) — an intent whose generation is gone is consumed
// into whatever turn prepares, so the fenced-skip assertion fails.
func TestInjectConsumeFencedStaleTokenNeverSplices(t *testing.T) {
	s, exec, _, conn, sessionID, _ := injectFixture(t)
	res := injectSend(t, s, conn, sessionID, "op-inj", nil, "stale draft")

	// A DIFFERENT issued token (the generation advanced, rotating scope).
	newer, ok := ParseActiveTarget("boot-A.2:3:8")
	require.True(t, ok)
	_, err := exec.ConsumeInject(t.Context(), sessionID, res.Item.ID, newer, nil)
	require.ErrorIs(t, err, ErrWebInjectFenced)
	// Nothing happened: the intent stays armed for the release path, no
	// transcript row, no receipt change.
	state, _ := itemStateOf(t, conn, res.Item.ID)
	require.Equal(t, StateLeased, state)
	require.Equal(t, 0, transcriptRowCount(t, conn, sessionID))
	require.Equal(t, "accepted", interruptReceipt(t, conn, sessionID, "op-inj"))
}

// TestInjectExpireRestoresRefsAndKeepsDraftRecoverable.
// MUTATION: in inject.go ExpireInject remove the release-restore
// UnfreezeWebQueueExecution call (replace its params' AttemptFence
// `sql.NullInt64{Int64: interruptIntentFence, Valid: true}` with
// `sql.NullInt64{Int64: 1, Valid: true}` — compiles) — the reserved refs
// stay leased after the release, failing the pending assertion.
func TestInjectExpireRestoresRefsAndKeepsDraftRecoverable(t *testing.T) {
	s, _, _, conn, sessionID, _ := injectFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	injectSend(t, s, conn, sessionID, "op-inj", []ItemRef{{ItemID: itemID, ExpectRevision: revision}}, "kept draft")

	res, err := s.ExpireInject(t.Context(), conn, sessionID, "op-inj")
	require.NoError(t, err)
	require.Equal(t, OutcomeExpired, res.Receipt.Outcome)
	// The refs returned to their prior pending states.
	state, execID, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StatePending, state)
	require.Empty(t, execID)
	// The intent left the hold as canceled history carrying the typed
	// reason, with the retained draft recoverable in its payload.
	intentState, _, payload, lastErr, _ := interruptRow(t, conn, res.Item.ID)
	require.Equal(t, StateCanceled, intentState)
	require.Equal(t, ReasonGenerationGone, lastErr)
	require.Contains(t, payload, "kept draft")
	require.NotContains(t, payload, "webQueueInject", "the token marker never survives into history")
	// No transcript row: the model is not guaranteed to have seen it.
	require.Equal(t, 0, transcriptRowCount(t, conn, sessionID))
	// The released ref is ordinary pending work again: the dispatcher's
	// ready prefix promotes it (payload text in the promoted aggregate).
	require.Equal(t, int64(1), pendingCount(t, conn, sessionID))
}

// TestInjectDraftOnlyIntentHoldsItsSlot.
// MUTATION: dropping the webQueueInject term from
// CountWebQueuePendingItems admits a second item past the cap.
func TestInjectDraftOnlyIntentHoldsItsSlot(t *testing.T) {
	_, _, _, conn, sessionID, _ := injectFixture(t)
	quota := DefaultQuota()
	quota.PendingItems = 1
	tight := NewStore(quota)

	injectSend(t, tight, conn, sessionID, "op-inj", nil, "holds the slot")
	_, err := tight.Admit(t.Context(), conn, Admit{SessionID: sessionID, ClientOpID: "op-late", Content: "late"})
	ref, ok := RefusalOf(err)
	require.True(t, ok)
	require.Equal(t, ReasonPendingCap, ref.Reason)

	_, err = tight.ExpireInject(t.Context(), conn, sessionID, "op-inj")
	require.NoError(t, err)
	_, err = tight.Admit(t.Context(), conn, Admit{SessionID: sessionID, ClientOpID: "op-late2", Content: "late"})
	require.NoError(t, err, "the released intent frees its slot")
}

// TestInjectReconcileFollowsGenerationLiveness: an intent is left alone while
// its generation is live, however long that takes, and released once it ends.
// MUTATION: skipping the live predicate in ReconcileInjects releases it early.
func TestInjectReconcileFollowsGenerationLiveness(t *testing.T) {
	s, exec, _, conn, sessionID, clk := injectFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	held := injectSend(t, s, conn, sessionID, "op-inj", []ItemRef{{ItemID: itemID, ExpectRevision: revision}}, "live turn draft")

	clk.now = clk.now.Add(time.Hour)
	n, err := exec.ReconcileInjects(t.Context(), sessionID, func(string) bool { return true })
	require.NoError(t, err)
	require.Equal(t, int64(0), n, "a live generation keeps its intent")

	ended := func(string) bool { return false }
	n, err = exec.ReconcileInjects(t.Context(), sessionID, ended)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	state, _, _, _, _ := interruptRow(t, conn, itemID)
	require.Equal(t, StatePending, state, "the reserved ref is restored")
	require.Equal(t, "expired", interruptReceipt(t, conn, sessionID, "op-inj"))
	intentState, _, payload, lastErr, _ := interruptRow(t, conn, held.Item.ID)
	require.Equal(t, StateCanceled, intentState)
	require.Equal(t, ReasonGenerationGone, lastErr)
	require.Contains(t, payload, "live turn draft", "the retained draft stays recoverable")
	require.Equal(t, 0, transcriptRowCount(t, conn, sessionID))

	n, err = exec.ReconcileInjects(t.Context(), sessionID, ended)
	require.NoError(t, err)
	require.Equal(t, int64(0), n)
}

// TestInjectConsumedButUnconfirmedSettlesUncertain: the turn ends between the
// consume and the confirmation: the outcome is unknown, never done, and a late
// confirmation changes nothing.
// MUTATION: releasing an executing intent as expired instead of uncertain.
func TestInjectConsumedButUnconfirmedSettlesUncertain(t *testing.T) {
	s, exec, _, conn, sessionID, _ := injectFixture(t)
	res := injectSend(t, s, conn, sessionID, "op-inj", nil, "maybe sent")
	_, err := exec.ConsumeInject(t.Context(), sessionID, res.Item.ID, issuedToken(t), nil)
	require.NoError(t, err)

	n, err := exec.ReconcileInjects(t.Context(), sessionID, func(string) bool { return false })
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	state, _ := itemStateOf(t, conn, res.Item.ID)
	require.Equal(t, StateUncertain, state)
	require.Equal(t, "uncertain", interruptReceipt(t, conn, sessionID, "op-inj"))

	require.ErrorIs(t, exec.ConfirmInject(t.Context(), sessionID, res.Item.ID), ErrWebInjectIntentGone)
	require.Equal(t, "uncertain", interruptReceipt(t, conn, sessionID, "op-inj"))
}

// TestInjectDispatcherNeverPromotesIntentHold.
// MUTATION: in inject.go injectSendMirror change the intent insert's state
// by reusing web_queue.sql's ordinary InsertWebQueueItem (pending) instead
// of intentReserveInsert — the intent becomes dispatchable work, the
// dispatcher promotes it into a pump row, and the zero-pump-rows assertion
// fails.
func TestInjectDispatcherNeverPromotesIntentHold(t *testing.T) {
	s, _, dispatcher, conn, sessionID, _ := injectFixture(t)
	itemID, revision := interruptSeedItem(t, s, conn, sessionID, "op-item", "queued work")
	injectSend(t, s, conn, sessionID, "op-inj", []ItemRef{{ItemID: itemID, ExpectRevision: revision}}, "draft")

	_, promoted, err := dispatcher.Promote(t.Context(), sessionID)
	require.NoError(t, err)
	require.False(t, promoted, "a session holding only an inject intent admits nothing")
	var pumpRows int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM session_run_queue WHERE session_id = ?`, sessionID).Scan(&pumpRows))
	require.Equal(t, int64(0), pumpRows)
}

// ---- small helpers ----------------------------------------------------------

// itemStateOf reads (state, execution_outcome) for one item.
func itemStateOf(t *testing.T, conn *sql.DB, itemID string) (string, string) {
	t.Helper()
	var state, outcome string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT state, COALESCE(execution_outcome,'') FROM web_queue_items WHERE id = ?`, itemID).
		Scan(&state, &outcome))
	return state, outcome
}

// pendingCount counts the session's pending items.
func pendingCount(t *testing.T, conn *sql.DB, sessionID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = 'pending'`, sessionID).Scan(&n))
	return n
}

// injectPromoteForTest freezes one pending item with the production Phase P
// CAS, modeling a racing promotion, and returns the bumped revision.
func (s *Store) injectPromoteForTest(t *testing.T, conn *sql.DB, sessionID, itemID string) int64 {
	t.Helper()
	q := db.New(conn)
	row, err := q.GetWebQueueItem(t.Context(), db.GetWebQueueItemParams{SessionID: sessionID, ID: itemID})
	require.NoError(t, err)
	n, err := q.PromoteWebQueueItemCAS(t.Context(), db.PromoteWebQueueItemCASParams{
		ExecutionID:  sql.NullString{String: "wqe_test", Valid: true},
		AttemptFence: sql.NullInt64{Int64: 7, Valid: true},
		UpdatedAt:    s.now(),
		SessionID:    sessionID,
		ID:           itemID,
		Revision:     row.Revision,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	return row.Revision + 1
}
