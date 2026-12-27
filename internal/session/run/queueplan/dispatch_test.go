package queueplan

// Branch 5 dispatch-level CI regression for the web queue's exactly-once
// path (docs/plans/2026-12-26-web-server-queue-plan.md sec.5.2 duplicate/
// replay, retry identity, frozen race, competing promotion, pre-marker
// restart; sec.6 rows "enqueue -> replay same op (lost ack)", "duplicate
// after pump row deleted", "SIGKILL before dispatch commit", "edit/remove
// vs promotion freeze race"). Execution (Phase E) is another agent's file;
// here the post-promotion row surgery (failed settle, pump-row ack/delete,
// pre-marker unfreeze) is expressed as the same SQL contracts sec.2.2 and
// sec.3.2 pin, so each test guards a dispatcher/store guarantee that holds
// no matter which process performs the row surgery. Each test names the
// one-line mutation that breaks it. The store-level analogues (digest
// mismatch on a fresh replay, edit/remove vs a raw freeze CAS, retry item
// identity) live in store_admission_test.go; dispatcher_test.go owns the
// promotion-scan shape tests.

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ---- dispatch fixtures -----------------------------------------------------

// dispatchHandles pins one writer handle as the session's handle.
func dispatchHandles(conn *sql.DB) HandlesFunc {
	return func(ctx context.Context, sessionID string) (*sql.DB, func(), error) {
		return conn, func() {}, nil
	}
}

// enableWire turns the dispatcher on for one test (the package global is
// boot-scoped; tests never run in parallel).
func enableWire(t *testing.T) {
	t.Helper()
	SetWireEnabled(true)
	t.Cleanup(func() { SetWireEnabled(false) })
}

// newDispatchFixture migrates one database, seeds one session and returns
// the store, a dispatcher over one writer handle, that handle, the session
// id and the database path (for a second racing writer).
func newDispatchFixture(t *testing.T) (*Store, *Dispatcher, *sql.DB, string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dispatch.db")
	conn := openQueueWriter(t, path)
	sessionID := "sess-dispatch"
	seedQueueSession(t, conn, sessionID)
	store := NewStore(DefaultQuota())
	d := NewDispatcher(store, dispatchHandles(conn), nil, nil)
	return store, d, conn, sessionID, path
}

// pumpRowCount counts the durable pump rows a session currently holds.
func pumpRowCount(t *testing.T, conn *sql.DB, sessionID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM session_run_queue WHERE session_id = ?`, sessionID).Scan(&n))
	return n
}

// deletePumpRows models the pump ack deleting a settled row
// (internal/store/db/sql/run_queue.sql:47-113).
func deletePumpRows(t *testing.T, conn *sql.DB, sessionID string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		`DELETE FROM session_run_queue WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
}

// itemExecutionID reads web_queue_items.execution_id for one id ("" when
// null): row snapshots taken before a promotion are stale by design.
func itemExecutionID(t *testing.T, conn *sql.DB, itemID string) string {
	t.Helper()
	var exec sql.NullString
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT execution_id FROM web_queue_items WHERE id = ?`, itemID).Scan(&exec))
	return exec.String
}

// failItemAt models a post-marker provider failure on one item (marker
// present, outcome recorded) -- the state Phase E leaves behind.
func failItemAt(t *testing.T, conn *sql.DB, itemID string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		`UPDATE web_queue_items SET state = 'failed', execution_outcome = 'provider_error' WHERE id = ?`, itemID)
	require.NoError(t, err)
}

// unfreezeLeased models the pre-marker unfreeze after a crash before the
// possibly-started marker (sec.3.3): the old pump job is invalidated and
// its rows return to pending with the stale execution identity retired.
func unfreezeLeased(t *testing.T, conn *sql.DB, sessionID string) {
	t.Helper()
	deletePumpRows(t, conn, sessionID)
	_, err := conn.ExecContext(t.Context(),
		`UPDATE web_queue_items SET state = 'pending', execution_id = NULL, attempt_fence = NULL
		 WHERE session_id = ? AND state = 'leased'`, sessionID)
	require.NoError(t, err)
}

// distinctExecutionIDs counts the execution identities a session's rows
// carry; more than one at rest means a second execution was created.
func distinctExecutionIDs(t *testing.T, conn *sql.DB, sessionID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(DISTINCT execution_id) FROM web_queue_items
		 WHERE session_id = ? AND execution_id IS NOT NULL`, sessionID).Scan(&n))
	return n
}

// ---- tests -----------------------------------------------------------------

// TestDispatcherLostAckReplaySettlesFromReceipt (sec.5.2a): the server
// commits admission and the reply is lost; the client replays the same op
// -- before and after promotion -- and always settles on the same item,
// with one receipt, one item and one pump row for the whole session.
//
// MUTATION: in ops.go Admit's replay branch change `return res, nil` to
// `return Result{}, nil` -- the replayed op answers empty instead of
// settling from its receipt and this test fails on the item identity.
func TestDispatcherLostAckReplaySettlesFromReceipt(t *testing.T) {
	store, d, conn, sessionID, _ := newDispatchFixture(t)
	ctx := t.Context()

	res := admitOK(t, store, conn, sessionID, "op-1", "hello")

	// Lost ack: the client replays the same op before any promotion.
	again, err := store.Admit(ctx, conn, Admit{SessionID: sessionID, ClientOpID: "op-1", Content: "hello"})
	require.NoError(t, err)
	require.Equal(t, res.Item.ID, again.Item.ID)
	require.Equal(t, int64(1), again.Item.Revision)
	require.Equal(t, int64(1), receiptCount(t, conn, sessionID))
	require.Equal(t, int64(1), itemCount(t, conn, sessionID, StatePending))

	// The dispatcher promotes the prefix once; both replies name one item.
	enableWire(t)
	promotion, promoted, err := d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, []string{res.Item.ID}, promotion.ItemIDs)
	require.Equal(t, "hello", promotion.Joined)
	require.Equal(t, StateLeased, itemState(t, conn, res.Item.ID))

	// Lost ack after commit: the replay still settles from the receipt,
	// on the now-leased item, and writes nothing new.
	again, err = store.Admit(ctx, conn, Admit{SessionID: sessionID, ClientOpID: "op-1", Content: "hello"})
	require.NoError(t, err)
	require.Equal(t, res.Item.ID, again.Item.ID)
	require.Equal(t, OutcomeAccepted, again.Receipt.Outcome)
	require.Equal(t, int64(1), receiptCount(t, conn, sessionID))
	require.Equal(t, int64(1), itemCount(t, conn, sessionID, StateLeased))
	require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))

	// The frozen head pins the session: no second promotion, no second
	// pump row (the scan-shape mutation is named in dispatcher_test.go).
	_, promoted, err = d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.False(t, promoted)
	require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))
}

// TestDispatcherNoRerunAfterPumpRowDeleted (sec.5.2b, sec.6 "duplicate
// after pump row deleted"): the pump row was acked and deleted, the item
// settled failed post-marker, the receipt remains -- the replay settles
// from the receipt, and the dispatcher never creates a second execution or
// pump row for the session.
//
// MUTATION: in dispatcher.go Promote's scan switch change
// `case StatePending:` to `default:` -- the settled failed row re-enters
// the ready prefix, the pending-guarded CAS loses, and the second
// promotion answers a typed refusal instead of a clean promoted=false.
func TestDispatcherNoRerunAfterPumpRowDeleted(t *testing.T) {
	store, d, conn, sessionID, _ := newDispatchFixture(t)
	ctx := t.Context()

	res := admitOK(t, store, conn, sessionID, "op-1", "hello")
	enableWire(t)
	promotion, promoted, err := d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, promoted)

	// The pump row is acked and deleted; the item settles failed.
	failItemAt(t, conn, res.Item.ID)
	deletePumpRows(t, conn, sessionID)
	require.Equal(t, int64(0), pumpRowCount(t, conn, sessionID))

	// The client replays the same op: it settles from the receipt on the
	// failed item -- no second item, no second receipt.
	again, err := store.Admit(ctx, conn, Admit{SessionID: sessionID, ClientOpID: "op-1", Content: "hello"})
	require.NoError(t, err)
	require.Equal(t, res.Item.ID, again.Item.ID)
	require.Equal(t, StateFailed, again.Item.State)
	require.Equal(t, int64(1), itemCount(t, conn, sessionID, StateFailed))
	require.Equal(t, int64(1), receiptCount(t, conn, sessionID))

	// The dispatcher finds no pending row: nothing re-executes, no second
	// pump row, no second execution identity.
	_, promoted, err = d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.False(t, promoted)
	require.Equal(t, int64(0), pumpRowCount(t, conn, sessionID))
	require.Equal(t, int64(1), distinctExecutionIDs(t, conn, sessionID))
	require.Equal(t, promotion.ExecutionID, itemExecutionID(t, conn, res.Item.ID))
}

// TestDispatcherReplayDigestMismatchAfterSettle (sec.3.1, sec.5.2c): the
// same clientOpId replayed with different payload after the receipt
// outlived its pump row still answers failed{op_mismatch} -- the receipt's
// digest guards the replay even once the work is gone -- and changes no
// row and no pump row.
//
// MUTATION: in ops.go Admit's replay branch change
// `if row.OpDigest != digest {` to `if false && row.OpDigest != digest {`
// -- the digest guard disappears, the mismatching replay settles accepted
// and this test fails on the refusal.
func TestDispatcherReplayDigestMismatchAfterSettle(t *testing.T) {
	store, d, conn, sessionID, _ := newDispatchFixture(t)
	ctx := t.Context()

	res := admitOK(t, store, conn, sessionID, "op-1", "v1")
	enableWire(t)
	_, promoted, err := d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	failItemAt(t, conn, res.Item.ID)
	deletePumpRows(t, conn, sessionID)

	_, err = store.Admit(ctx, conn, Admit{SessionID: sessionID, ClientOpID: "op-1", Content: "v2"})
	requireRefusal(t, err, RefusalOpMismatch, ReasonDigestMismatch)

	// Nothing changed: one failed item at its promoted revision, one
	// receipt, no pump row resurrected.
	require.Equal(t, int64(1), itemCount(t, conn, sessionID, StateFailed))
	require.Equal(t, int64(2), itemRevision(t, conn, res.Item.ID))
	require.Equal(t, int64(1), receiptCount(t, conn, sessionID))
	require.Equal(t, int64(0), pumpRowCount(t, conn, sessionID))
}

// TestDispatcherRetryFreshExecutionIdentity (sec.3.1, sec.5.2d): after a
// post-marker failure the queue_retry creates a pending item with no
// execution identity, and the retry item's own promotion allocates a fresh
// execution id and attempt fence -- never the failed execution's -- with
// exactly one new pump row and the old identity retired on its failed row.
//
// MUTATION: in dispatcher.go Promote change
// `executionID := executionIDPrefix + uuid.NewString()` to a session-stable
// id -- the retry promotion reuses the failed execution's identity instead
// of allocating a fresh one and this test fails on execution id equality.
func TestDispatcherRetryFreshExecutionIdentity(t *testing.T) {
	store, d, conn, sessionID, _ := newDispatchFixture(t)
	ctx := t.Context()

	// Deterministic fences: one per promotion, strictly increasing.
	var nano int64 = 1
	d.clock = func() time.Time { nano++; return time.Unix(0, nano) }

	res := admitOK(t, store, conn, sessionID, "op-1", "original")
	enableWire(t)
	first, promoted, err := d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, promoted)

	// Post-marker failure settles the item failed; the pump row is acked
	// and deleted (sec.2.2 failure boundary iii).
	failItemAt(t, conn, res.Item.ID)
	deletePumpRows(t, conn, sessionID)

	// queue_retry with a new clientOpId: a new pending item carrying no
	// old execution identity (the store-level identity matrix is
	// TestRetryFreshIdentity in store_admission_test.go).
	retry := retryOK(t, store, conn, Retry{SessionID: sessionID, ClientOpID: "retry-1", ItemID: res.Item.ID, ExpectRevision: 2})
	require.NotEqual(t, res.Item.ID, retry.Item.ID)
	require.Equal(t, StatePending, retry.Item.State)
	require.Equal(t, "", retry.Item.ExecutionID)
	require.Equal(t, int64(0), retry.Item.AttemptFence)

	// The retry item's own promotion allocates a fresh identity.
	second, promoted, err := d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, []string{retry.Item.ID}, second.ItemIDs)
	require.NotEqual(t, first.ExecutionID, second.ExecutionID)
	require.NotEqual(t, first.AttemptFence, second.AttemptFence)
	require.Equal(t, "original", second.Joined)

	// Exactly one pump row (the new execution), the failed row keeps its
	// retired identity, and the session carries two distinct identities.
	require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))
	require.Equal(t, int64(2), distinctExecutionIDs(t, conn, sessionID))
	require.Equal(t, first.ExecutionID, itemExecutionID(t, conn, res.Item.ID))
	require.Equal(t, StateLeased, itemState(t, conn, retry.Item.ID))
}

// TestDispatcherEditLandsBeforeFreeze (sec.3.3 first half): an edit that
// lands before the promotion wins on the pending row, and the promotion
// freezes the edited text -- the joined prompt is the edited content.
//
// MUTATION: in ops.go Edit change `payload.Content = op.Content` to
// `payload.Content = ""` -- the edit drops its own text, the promotion
// joins an empty content and this test fails on the joined prompt.
func TestDispatcherEditLandsBeforeFreeze(t *testing.T) {
	store, d, conn, sessionID, _ := newDispatchFixture(t)

	res := admitOK(t, store, conn, sessionID, "op-1", "draft")
	edited := editOK(t, store, conn, Edit{
		SessionID: sessionID, ClientOpID: "edit-1",
		ItemID: res.Item.ID, ExpectRevision: 1, Content: "edited draft",
	})
	require.Equal(t, int64(2), edited.Item.Revision)

	enableWire(t)
	promotion, promoted, err := d.Promote(t.Context(), sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, "edited draft", promotion.Joined)
	require.Equal(t, StateLeased, itemState(t, conn, res.Item.ID))
	require.Equal(t, int64(3), itemRevision(t, conn, res.Item.ID))
	require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))
}

// TestDispatcherEditRefusedAfterFreeze (sec.3.3 second half): once the
// promotion has frozen the row, an edit carrying the pre-freeze expected
// revision is refused typed frozen, writes no receipt, and leaves the
// frozen row untouched -- the edit can never land after the freeze.
//
// MUTATION: in ops.go classifyEdit change the frozen branch's
// `ReasonFrozen` to `ReasonRevisionMismatch` -- a post-freeze edit is
// misnamed as a CAS loss and this test fails on the refusal reason.
func TestDispatcherEditRefusedAfterFreeze(t *testing.T) {
	store, d, conn, sessionID, _ := newDispatchFixture(t)
	ctx := t.Context()

	res := admitOK(t, store, conn, sessionID, "op-1", "draft")
	enableWire(t)
	_, promoted, err := d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, int64(2), itemRevision(t, conn, res.Item.ID))

	// The edit still carries its pre-freeze expected revision.
	_, err = store.Edit(ctx, conn, Edit{
		SessionID: sessionID, ClientOpID: "edit-late",
		ItemID: res.Item.ID, ExpectRevision: 1, Content: "late",
	})
	ref := requireRefusal(t, err, RefusalConflict, ReasonFrozen)
	require.Equal(t, int64(2), ref.CurrentRevision)

	// The frozen row is untouched: revision, state, identity, receipts.
	require.Equal(t, int64(2), itemRevision(t, conn, res.Item.ID))
	require.Equal(t, StateLeased, itemState(t, conn, res.Item.ID))
	require.Equal(t, int64(1), receiptCount(t, conn, sessionID))
	require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))
	require.NotEmpty(t, itemExecutionID(t, conn, res.Item.ID))
}

// TestDispatcherConcurrentEditAndRemoveVsPromotion (sec.3.3 freeze line,
// sec.6 "edit/remove vs promotion freeze race"): a queue_edit, a
// queue_remove and the promotion race the same ready prefix on independent
// writer handles. The freeze line is atomic: per raced item either the
// mutation landed before the freeze (row still pending at its CAS, the
// mutation's receipt persisted, the promotion joins the edited text or
// drops the removed item) or the promotion froze first (the mutation is
// refused typed frozen with no receipt and the leased row is untouched) --
// never both, and a loser's refusal never overwrites the frozen row.
//
// MUTATION: in ops.go classifyRemove change the frozen branch's
// `ReasonFrozen` to `ReasonRevisionMismatch` -- a remove that lost the race
// to the freeze is misnamed as a CAS loss and this test fails on the
// refusal reason. This reaches the assertions whenever the remove loses
// the race (the frozen-refusal branch of the concurrent interleaving); the
// SQL state-guard oracle it replaces never reaches them, because the
// revision guard and the classify precheck already reject a leased row
// before any state-guard deletion could land.
func TestDispatcherConcurrentEditAndRemoveVsPromotion(t *testing.T) {
	store, d, conn, sessionID, path := newDispatchFixture(t)
	editConn := openQueueWriter(t, path)
	removeConn := openQueueWriter(t, path)

	toEdit := admitOK(t, store, conn, sessionID, "op-edit", "edit me")
	toRemove := admitOK(t, store, conn, sessionID, "op-remove", "remove me")
	enableWire(t)

	var (
		wg                 sync.WaitGroup
		editErr, removeErr error
		prom               Promotion
		promoted           bool
		promErr            error
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		_, editErr = store.Edit(t.Context(), editConn, Edit{
			SessionID: sessionID, ClientOpID: "edit-race",
			ItemID: toEdit.Item.ID, ExpectRevision: 1, Content: "edited under race",
		})
	}()
	go func() {
		defer wg.Done()
		_, removeErr = store.Remove(t.Context(), removeConn, Remove{
			SessionID: sessionID, ClientOpID: "remove-race",
			ItemID: toRemove.Item.ID, ExpectRevision: 1,
		})
	}()
	go func() {
		defer wg.Done()
		prom, promoted, promErr = d.Promote(t.Context(), sessionID)
	}()
	wg.Wait()

	// Every racer finishes without an infrastructure error: a lost race is
	// a typed refusal, never a transport failure. The promotion itself never
	// loses here: the loser's scan runs after the winner's commit and finds
	// no pending prefix, answering clean promoted=false (sec.5.2), so any
	// promotion error is a broken serialization guarantee.
	require.NoError(t, promErr)
	if editErr != nil {
		requireRefusal(t, editErr, RefusalConflict, ReasonFrozen)
	}
	if removeErr != nil {
		requireRefusal(t, removeErr, RefusalConflict, ReasonFrozen)
	}

	// Freeze line for the edited item: the edit's receipt exists iff the
	// edit landed, and a landed edit is always the row's content -- before
	// or under the freeze -- while a refused edit leaves the frozen row at
	// its admitted content with no edit receipt.
	editLanded := editErr == nil
	content := itemContent(t, conn, toEdit.Item.ID)
	require.Equal(t, editLanded, receiptExists(t, conn, sessionID, "edit-race"),
		"a landed edit persists its receipt; a refused edit persists none")
	if editLanded {
		require.Equal(t, "edited under race", content)
	} else {
		require.Equal(t, "edit me", content)
		require.Equal(t, StateLeased, itemState(t, conn, toEdit.Item.ID),
			"a refused edit means the promotion froze the row")
	}

	// Freeze line for the removed item: canceled iff the remove landed; a
	// refused remove leaves the frozen leased row untouched.
	removeLanded := removeErr == nil
	require.Equal(t, removeLanded, receiptExists(t, conn, sessionID, "remove-race"),
		"a landed remove persists its receipt; a refused remove persists none")
	if removeLanded {
		require.Equal(t, StateCanceled, itemState(t, conn, toRemove.Item.ID))
	} else {
		require.Equal(t, StateLeased, itemState(t, conn, toRemove.Item.ID),
			"a refused remove means the promotion froze the row")
	}

	// The promotion and the mutations never overlap: a removed item never
	// joins the committed frozen prefix. If the remove landed first, the
	// scan skipped the canceled row; if the promotion froze first, the
	// remove was refused frozen. A committed prefix containing the item
	// proves the remove never landed.
	removedInPrefix := false
	for _, id := range prom.ItemIDs {
		if id == toRemove.Item.ID {
			removedInPrefix = true
		}
	}
	require.False(t, removedInPrefix && removeLanded,
		"a removed item never joins the frozen prefix")
	if promoted {
		for _, id := range prom.ItemIDs {
			require.Equal(t, StateLeased, itemState(t, conn, id))
		}
		require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))
	}

	// Receipts stay exactly the admitted set plus the landed mutations.
	require.Equal(t, int64(2)+boolToInt(editLanded)+boolToInt(removeLanded),
		receiptCount(t, conn, sessionID))
}

// itemContent reads one item's payload text.
func itemContent(t *testing.T, conn *sql.DB, itemID string) string {
	t.Helper()
	var payload string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT payload_json FROM web_queue_items WHERE id = ?`, itemID).Scan(&payload))
	p, err := unmarshalPayload(payload)
	require.NoError(t, err)
	return p.Content
}

// receiptExists reports whether one client op carries a receipt.
func receiptExists(t *testing.T, conn *sql.DB, sessionID, clientOpID string) bool {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_ops WHERE session_id = ? AND client_op_id = ?`,
		sessionID, clientOpID).Scan(&n))
	return n == 1
}

// boolToInt is 1 for true, 0 for false.
func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// TestDispatcherCompetingPromotion (sec.5.2 negative "two dispatcher
// processes race the same prefix => exactly one pump row"): two dispatchers
// on independent writer handles race the same ready prefix; the write-tx
// serialization makes exactly one promote, the loser answers a clean
// promoted=false without error, and the session ends with one leased item,
// one execution identity and one pump row.
//
// MUTATION: in dispatcher.go Promote change the empty-prefix early return
// `return Promotion{}, false, nil` to a typed refusal error -- the racing
// loser, whose scan runs after the winner's commit and finds no pending
// prefix, then answers an error instead of the clean promoted=false the
// write-tx serialization guarantees, and this test fails on NoError. (The
// earlier `case StatePending:` widening oracle does not compile: Go
// rejects duplicate switch cases against `case StateLeased, StateExecuting:`.)
func TestDispatcherCompetingPromotion(t *testing.T) {
	store, _, conn, sessionID, path := newDispatchFixture(t)
	second := openQueueWriter(t, path)

	admitOK(t, store, conn, sessionID, "op-1", "hello")
	dA := NewDispatcher(store, dispatchHandles(conn), nil, nil)
	dB := NewDispatcher(store, dispatchHandles(second), nil, nil)
	enableWire(t)

	var (
		wg         sync.WaitGroup
		promA      Promotion
		promB      Promotion
		okA, okB   bool
		errA, errB error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		promA, okA, errA = dA.Promote(t.Context(), sessionID)
	}()
	go func() {
		defer wg.Done()
		promB, okB, errB = dB.Promote(t.Context(), sessionID)
	}()
	wg.Wait()

	// Exactly one winner, and the loser loses cleanly.
	require.NoError(t, errA)
	require.NoError(t, errB)
	require.True(t, okA != okB, "exactly one of the two racing promotions wins")
	winner := promA
	if okB {
		winner = promB
	}
	require.Equal(t, sessionID, winner.SessionID)
	require.Len(t, winner.ItemIDs, 1)

	// One leased item under one execution identity and one pump row.
	require.Equal(t, int64(1), itemCount(t, conn, sessionID, StateLeased))
	require.Equal(t, int64(1), distinctExecutionIDs(t, conn, sessionID))
	require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))
	require.Equal(t, winner.ExecutionID, itemExecutionID(t, conn, winner.ItemIDs[0]))
}

// TestDispatcherPreMarkerRestartReplaysAndRepromotes (sec.5.2 failing
// test's durable half, sec.3.2/3.3 pre-marker branch, sec.6 "SIGKILL
// before dispatch commit"): after a crash before the possibly-started
// marker the promoted rows unfreeze to pending with the stale identity
// retired, the reconnecting client's replay of the same op settles from
// its surviving receipt on the re-pending item (with no resurrected
// identity), and the next promotion allocates a fresh execution id and
// fence over the same accepted items with exactly one pump row.
//
// MUTATION: in dispatcher.go Promote change `fence := d.clock().UnixNano()`
// to `fence := int64(0)` -- every promotion allocates the same degenerate
// fence, so the restarted execution never supersedes the stale lease
// (sec.3.3) and this test fails on fence inequality.
func TestDispatcherPreMarkerRestartReplaysAndRepromotes(t *testing.T) {
	store, d, conn, sessionID, _ := newDispatchFixture(t)
	ctx := t.Context()

	// Deterministic fences: one per promotion, strictly increasing.
	var nano int64 = 1
	d.clock = func() time.Time { nano++; return time.Unix(0, nano) }

	res := admitOK(t, store, conn, sessionID, "op-1", "hello")
	enableWire(t)
	first, promoted, err := d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, promoted)

	// SIGKILL before the start marker: nothing marked, so the pre-marker
	// unfreeze returns the rows to pending and retires the identity.
	unfreezeLeased(t, conn, sessionID)
	require.Equal(t, int64(0), pumpRowCount(t, conn, sessionID))
	require.Equal(t, int64(1), itemCount(t, conn, sessionID, StatePending))
	require.Equal(t, int64(0), distinctExecutionIDs(t, conn, sessionID))

	// The client reconnects and replays the same op: it settles from the
	// surviving receipt, on the same re-pending item, with no identity
	// resurrected and nothing new written.
	again, err := store.Admit(ctx, conn, Admit{SessionID: sessionID, ClientOpID: "op-1", Content: "hello"})
	require.NoError(t, err)
	require.Equal(t, res.Item.ID, again.Item.ID)
	require.Equal(t, StatePending, again.Item.State)
	require.Equal(t, "", again.Item.ExecutionID)
	require.Equal(t, int64(0), again.Item.AttemptFence)
	require.Equal(t, OutcomeAccepted, again.Receipt.Outcome)
	require.Equal(t, int64(1), receiptCount(t, conn, sessionID))
	require.Equal(t, int64(1), itemCount(t, conn, sessionID, StatePending))

	// The next promotion re-aggregates the same accepted items under a
	// fresh identity (sec.3.1: nothing user-visible happened pre-marker).
	second, promoted, err := d.Promote(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, []string{res.Item.ID}, second.ItemIDs)
	require.NotEqual(t, first.ExecutionID, second.ExecutionID)
	require.NotEqual(t, first.AttemptFence, second.AttemptFence)
	require.Equal(t, "hello", second.Joined)
	require.Equal(t, int64(1), pumpRowCount(t, conn, sessionID))
	require.Equal(t, StateLeased, itemState(t, conn, res.Item.ID))
}
