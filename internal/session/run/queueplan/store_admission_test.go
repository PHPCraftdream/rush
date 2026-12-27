package queueplan

// CI-only tests for the web queue durable data layer (branch 3 of
// docs/plans/2026-12-26-web-server-queue-plan.md). Each test guards one
// documented behavior (sec.1.1, sec.3.1, sec.3.3, sec.3.4, sec.4.1,
// sec.4.2, sec.4.5) and names, in the comment above it, the exact
// one-line mutation whose removal-of-behavior makes it fail.

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/stretchr/testify/require"
)

// ---- fixtures --------------------------------------------------------------

// queueClock is a controllable store clock (blob-expiry test).
type queueClock struct {
	now time.Time
}

func newQueueClock() *queueClock {
	return &queueClock{now: time.Unix(1_700_000_000, 0).UTC()}
}

// openQueueWriter opens one writer handle on a migrated throwaway database.
// The pragmas come from the build-tagged openQueueConn fixture: busy_timeout
// serializes the two writers of a test; _txlock=immediate makes every BeginTx
// take the write lock at BEGIN, so a writer never hits BUSY_SNAPSHOT after
// reading inside its own transaction.
func openQueueWriter(t *testing.T, path string) *sql.DB {
	t.Helper()
	conn := openQueueConn(t, path)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, migrater.Migrate(t.Context(), conn))
	return conn
}

// seedQueueSession inserts the one session row every fixture uses.
func seedQueueSession(t *testing.T, conn *sql.DB, sessionID string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		`INSERT INTO sessions (id, title, created_at, updated_at) VALUES (?, 'queue-test', strftime('%s','now'), strftime('%s','now'))`,
		sessionID)
	require.NoError(t, err)
}

// newQueueFixture migrates one database, seeds one session and returns the
// store plus two independent writer handles for the concurrency tests.
func newQueueFixture(t *testing.T, quota Quota) (s *Store, a *sql.DB, b *sql.DB, sessionID string) {
	s, a, b, sessionID, _ = newQueueFixtureAt(t, quota, newQueueClock())
	return s, a, b, sessionID
}

// newQueueFixtureAt is newQueueFixture with an explicit database path and
// clock, for tests that need a third writer handle or a mutable clock.
func newQueueFixtureAt(t *testing.T, quota Quota, clk *queueClock) (*Store, *sql.DB, *sql.DB, string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "queue.db")
	sessionID := "sess-queue"
	if clk == nil {
		clk = newQueueClock()
	}
	s := NewStoreWithClock(quota, func() time.Time { return clk.now })
	a := openQueueWriter(t, path)
	b := openQueueWriter(t, path)
	seedQueueSession(t, a, sessionID)
	return s, a, b, sessionID, path
}

// setItemState injects an item state directly (promotion/execution do not
// exist in branch 3; tests simulate post-promotion states at the row).
func setItemState(t *testing.T, conn *sql.DB, itemID, state string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		`UPDATE web_queue_items SET state = ? WHERE id = ?`, state, itemID)
	require.NoError(t, err)
}

// failItem simulates a post-marker execution failure on one item.
func failItem(t *testing.T, conn *sql.DB, itemID string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		`UPDATE web_queue_items SET state = 'failed', execution_outcome = 'provider_error' WHERE id = ?`, itemID)
	require.NoError(t, err)
}

// doneItem simulates a settled execution on one item (done rows are
// terminal: not editable, not removable, not retryable -- sec.3.3).
func doneItem(t *testing.T, conn *sql.DB, itemID string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		`UPDATE web_queue_items SET state = 'done', execution_outcome = 'ok' WHERE id = ?`, itemID)
	require.NoError(t, err)
}

// freezeItemCAS is the dispatcher's freeze expressed as the same SQL
// contract the promotion transaction will use (sec.2.2 Phase P): one
// pending -> leased CAS guarded on state, so the race with a concurrent
// mutation is decided by the row, not by goroutine timing.
func freezeItemCAS(t *testing.T, conn *sql.DB, itemID string) bool {
	t.Helper()
	res, err := conn.ExecContext(t.Context(),
		`UPDATE web_queue_items SET state = 'leased', attempt_fence = 1 WHERE id = ? AND state = 'pending'`, itemID)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	return n == 1
}

func receiptCount(t *testing.T, conn *sql.DB, sessionID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_ops WHERE session_id = ?`, sessionID).Scan(&n))
	return n
}

func opReceiptCount(t *testing.T, conn *sql.DB, sessionID, clientOpID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_ops WHERE session_id = ? AND client_op_id = ?`, sessionID, clientOpID).Scan(&n))
	return n
}

func itemCount(t *testing.T, conn *sql.DB, sessionID, state string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND state = ?`, sessionID, state).Scan(&n))
	return n
}

func itemRevision(t *testing.T, conn *sql.DB, itemID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT revision FROM web_queue_items WHERE id = ?`, itemID).Scan(&n))
	return n
}

func blobCount(t *testing.T, conn *sql.DB, sessionID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_blobs WHERE session_id = ?`, sessionID).Scan(&n))
	return n
}

// blobRow fetches (state, committed_item_id, exists) for one sha256.
func blobRow(t *testing.T, conn *sql.DB, sessionID, sha string) (string, sql.NullString, bool) {
	t.Helper()
	var state string
	var committed sql.NullString
	err := conn.QueryRowContext(t.Context(),
		`SELECT state, committed_item_id FROM web_queue_blobs WHERE session_id = ? AND sha256 = ?`,
		sessionID, sha).Scan(&state, &committed)
	if err == sql.ErrNoRows {
		return "", sql.NullString{}, false
	}
	require.NoError(t, err)
	return state, committed, true
}

// ---- small assertions ------------------------------------------------------

func requireRefusal(t *testing.T, err error, code RefusalCode, reason string) *Refusal {
	t.Helper()
	require.Error(t, err)
	r, ok := RefusalOf(err)
	require.True(t, ok, "expected a *Refusal, got: %v", err)
	require.Equal(t, code, r.Code)
	require.Equal(t, reason, r.Reason)
	return r
}

func admitOK(t *testing.T, s *Store, h *sql.DB, sessionID, clientOpID, content string, atts ...Attachment) Result {
	t.Helper()
	res, err := s.Admit(t.Context(), h, Admit{SessionID: sessionID, ClientOpID: clientOpID, Content: content, Attachments: atts})
	require.NoError(t, err)
	require.Equal(t, OutcomeAccepted, res.Receipt.Outcome)
	return res
}

func editOK(t *testing.T, s *Store, h *sql.DB, op Edit) Result {
	t.Helper()
	res, err := s.Edit(t.Context(), h, op)
	require.NoError(t, err)
	require.Equal(t, OutcomeAccepted, res.Receipt.Outcome)
	return res
}

func removeOK(t *testing.T, s *Store, h *sql.DB, op Remove) Result {
	t.Helper()
	res, err := s.Remove(t.Context(), h, op)
	require.NoError(t, err)
	require.Equal(t, OutcomeAccepted, res.Receipt.Outcome)
	return res
}

func retryOK(t *testing.T, s *Store, h *sql.DB, op Retry) Result {
	t.Helper()
	res, err := s.Retry(t.Context(), h, op)
	require.NoError(t, err)
	require.Equal(t, OutcomeAccepted, res.Receipt.Outcome)
	return res
}

func summaryTotal(summary map[string]int64) int64 {
	var n int64
	for _, c := range summary {
		n += c
	}
	return n
}

func maxSeq(items []Item) int64 {
	var m int64
	for _, it := range items {
		if it.Seq > m {
			m = it.Seq
		}
	}
	return m
}

// itemState reads web_queue_items.state for one id.
func itemState(t *testing.T, conn *sql.DB, itemID string) string {
	t.Helper()
	var state string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT state FROM web_queue_items WHERE id = ?`, itemID).Scan(&state))
	return state
}

// retryCount counts items sharing one client_op_id (retry identity is per op).
func retryCount(t *testing.T, conn *sql.DB, sessionID, clientOpID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM web_queue_items WHERE session_id = ? AND client_op_id = ?`, sessionID, clientOpID).Scan(&n))
	return n
}

// ---- tests -----------------------------------------------------------------

// mutation: in ops.go Admit's replay branch change `if row.OpDigest != digest {` to `if digest != digest {` -- the replay would settle accepted and this test fails.
func TestAdmitReplayDigestMismatch(t *testing.T) {
	s, a, _, sessionID := newQueueFixture(t, DefaultQuota())
	ctx := t.Context()

	first := admitOK(t, s, a, sessionID, "op-1", "first")
	require.Equal(t, int64(1), first.Item.Revision)

	_, err := s.Admit(ctx, a, Admit{SessionID: sessionID, ClientOpID: "op-1", Content: "second"})
	ref := requireRefusal(t, err, RefusalOpMismatch, ReasonDigestMismatch)
	require.Equal(t, first.Item.ID, ref.ItemID)

	require.Equal(t, int64(1), itemCount(t, a, sessionID, StatePending))
	require.Equal(t, int64(1), receiptCount(t, a, sessionID))
	require.Equal(t, int64(1), itemRevision(t, a, first.Item.ID))
}

// mutation: in ops.go beginMutate change `return tx, q, row, true, nil` to `return tx, q, row, false, nil` -- the frozen replay stops settling from its receipt and the concurrent loser stops answering from the receipt.
func TestReplayAnswersBeforeStateCheck(t *testing.T) {
	s, a, b, sessionID := newQueueFixture(t, DefaultQuota())
	ctx := t.Context()

	seed := admitOK(t, s, a, sessionID, "seed-1", "seed")
	itemID := seed.Item.ID
	editOK(t, s, a, Edit{SessionID: sessionID, ClientOpID: "edit-1", ItemID: itemID, ExpectRevision: 1, Content: "edited"})
	require.Equal(t, int64(2), itemRevision(t, a, itemID))

	// Freeze the row: a replay must still settle from its receipt (sec.3.3).
	setItemState(t, a, itemID, StateLeased)
	res, err := s.Edit(ctx, a, Edit{SessionID: sessionID, ClientOpID: "edit-1", ItemID: itemID, ExpectRevision: 1, Content: "edited"})
	require.NoError(t, err)
	require.Equal(t, itemID, res.Item.ID)
	require.Equal(t, int64(2), itemRevision(t, a, itemID))
	require.Equal(t, int64(2), receiptCount(t, a, sessionID))

	// Two writers race the SAME clientOpID: both settle accepted on the
	// same item, exactly one row and one receipt exist (sec.3.1).
	var (
		wg   sync.WaitGroup
		resA Result
		resB Result
		errA error
		errB error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resA, errA = s.Admit(ctx, a, Admit{SessionID: sessionID, ClientOpID: "race-1", Content: "race"})
	}()
	go func() {
		defer wg.Done()
		resB, errB = s.Admit(ctx, b, Admit{SessionID: sessionID, ClientOpID: "race-1", Content: "race"})
	}()
	wg.Wait()
	require.NoError(t, errA)
	require.NoError(t, errB)
	_, mismatchA := RefusalOf(errA)
	_, mismatchB := RefusalOf(errB)
	require.False(t, mismatchA)
	require.False(t, mismatchB)
	require.Equal(t, resA.Item.ID, resB.Item.ID)
	// The session holds the seed admit, the edit and exactly one race
	// receipt; the seed is leased by then, so exactly one pending row.
	require.Equal(t, int64(3), receiptCount(t, a, sessionID))
	require.Equal(t, int64(1), opReceiptCount(t, a, sessionID, "race-1"))
	require.Equal(t, int64(1), itemCount(t, a, sessionID, StatePending))
}

// mutation: in internal/store/db/sql/web_queue.sql change UpdateWebQueueItemEditCAS's `AND state = 'pending'` to `AND (state = 'pending' OR state = state)` and re-run sqlc generate -- the placeholder survives so the generated params and store.go still compile, but a leased row would take the edit and this test fails. (The Go pre-check was removed this round; the SQL predicate is the authority.)
func TestFreezeRefusesMutations(t *testing.T) {
	for _, state := range []string{StateLeased, StateExecuting} {
		s, a, _, sessionID := newQueueFixture(t, DefaultQuota())
		seed := admitOK(t, s, a, sessionID, "seed-1", "seed")
		itemID := seed.Item.ID
		setItemState(t, a, itemID, state)

		_, err := s.Edit(t.Context(), a, Edit{SessionID: sessionID, ClientOpID: "e-" + state, ItemID: itemID, ExpectRevision: 1, Content: "x"})
		ref := requireRefusal(t, err, RefusalConflict, ReasonFrozen)
		require.Equal(t, int64(1), ref.CurrentRevision)

		_, err = s.Remove(t.Context(), a, Remove{SessionID: sessionID, ClientOpID: "r-" + state, ItemID: itemID, ExpectRevision: 1})
		requireRefusal(t, err, RefusalConflict, ReasonFrozen)

		_, err = s.Retry(t.Context(), a, Retry{SessionID: sessionID, ClientOpID: "t-" + state, ItemID: itemID, ExpectRevision: 1})
		requireRefusal(t, err, RefusalConflict, ReasonNotRetryable)

		require.Equal(t, int64(1), receiptCount(t, a, sessionID))
		require.Equal(t, int64(1), itemCount(t, a, sessionID, state))
		require.Equal(t, int64(1), itemRevision(t, a, itemID))
	}

	// done is terminal: past the edit line, not removable, not retryable
	// (sec.3.3); only the admit persisted a receipt.
	s, a, _, sessionID := newQueueFixture(t, DefaultQuota())
	seed := admitOK(t, s, a, sessionID, "seed-done", "seed")
	doneItem(t, a, seed.Item.ID)

	_, err := s.Edit(t.Context(), a, Edit{SessionID: sessionID, ClientOpID: "e-done", ItemID: seed.Item.ID, ExpectRevision: 1, Content: "x"})
	ref := requireRefusal(t, err, RefusalConflict, ReasonNotEditable)
	require.Equal(t, int64(1), ref.CurrentRevision)

	_, err = s.Remove(t.Context(), a, Remove{SessionID: sessionID, ClientOpID: "r-done", ItemID: seed.Item.ID, ExpectRevision: 1})
	requireRefusal(t, err, RefusalConflict, ReasonNotRemovable)

	_, err = s.Retry(t.Context(), a, Retry{SessionID: sessionID, ClientOpID: "t-done", ItemID: seed.Item.ID, ExpectRevision: 1})
	requireRefusal(t, err, RefusalConflict, ReasonNotRetryable)

	require.Equal(t, int64(1), receiptCount(t, a, sessionID))
	require.Equal(t, int64(1), itemRevision(t, a, seed.Item.ID))

	// canceled is already removed: not editable, not removable again, not
	// retryable; admit + remove = 2 receipts.
	s, a, _, sessionID = newQueueFixture(t, DefaultQuota())
	seed = admitOK(t, s, a, sessionID, "seed-cx", "seed")
	removeOK(t, s, a, Remove{SessionID: sessionID, ClientOpID: "rm-cx", ItemID: seed.Item.ID, ExpectRevision: 1})

	_, err = s.Edit(t.Context(), a, Edit{SessionID: sessionID, ClientOpID: "e-cx", ItemID: seed.Item.ID, ExpectRevision: 2, Content: "x"})
	ref = requireRefusal(t, err, RefusalConflict, ReasonNotEditable)
	require.Equal(t, int64(2), ref.CurrentRevision)

	_, err = s.Remove(t.Context(), a, Remove{SessionID: sessionID, ClientOpID: "r-cx", ItemID: seed.Item.ID, ExpectRevision: 2})
	requireRefusal(t, err, RefusalConflict, ReasonNotRemovable)

	_, err = s.Retry(t.Context(), a, Retry{SessionID: sessionID, ClientOpID: "t-cx", ItemID: seed.Item.ID, ExpectRevision: 2})
	requireRefusal(t, err, RefusalConflict, ReasonNotRetryable)

	require.Equal(t, int64(2), receiptCount(t, a, sessionID))
	require.Equal(t, int64(2), itemRevision(t, a, seed.Item.ID))
}

// mutation: the race exercises the same CAS predicates as TestFreezeRefusesMutations (in internal/store/db/sql/web_queue.sql change UpdateWebQueueItemEditCAS's `AND state = 'pending'` to `AND (state = 'pending' OR state = state)` and re-run sqlc generate -- a leased row would take the edit). A leased row with no pending item also pins the refusal order: moving Edit's budget check before its CAS answers quota_limited instead of frozen.
func TestFreezeRace(t *testing.T) {
	ctx := t.Context()

	// edit vs freeze: plan 3.3 permits either order -- an edit that lands
	// before the freeze (row still pending, revision bumped, then leased)
	// or a frozen refusal after it. The edit must never land after the
	// freeze, and receipts must match the outcome.
	s, a, b, sessionID := newQueueFixture(t, DefaultQuota())
	seed := admitOK(t, s, a, sessionID, "seed-1", "seed")
	var editRes Result
	var editErr error
	var frozen bool
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		editRes, editErr = s.Edit(ctx, a, Edit{SessionID: sessionID, ClientOpID: "fr-edit", ItemID: seed.Item.ID, ExpectRevision: 1, Content: "fr"})
	}()
	go func() {
		defer wg.Done()
		frozen = freezeItemCAS(t, b, seed.Item.ID)
	}()
	wg.Wait()
	require.True(t, frozen, "the freeze CAS cannot lose while the edit keeps the row pending")
	require.Equal(t, StateLeased, itemState(t, a, seed.Item.ID), "the row is leased either way")
	if editErr == nil {
		require.Equal(t, int64(2), itemRevision(t, a, seed.Item.ID))
		require.Equal(t, int64(2), receiptCount(t, a, sessionID))
		// The edit saw the row before the freeze.
		require.Equal(t, StatePending, editRes.Item.State)
	} else {
		ref := requireRefusal(t, editErr, RefusalConflict, ReasonFrozen)
		require.Equal(t, int64(1), ref.CurrentRevision)
		require.Equal(t, int64(1), receiptCount(t, a, sessionID))
	}

	// remove vs freeze: exactly one wins -- the remove CAS guards
	// pending/failed/uncertain, the freeze guards pending.
	s, a, b, sessionID = newQueueFixture(t, DefaultQuota())
	seed2 := admitOK(t, s, a, sessionID, "seed-2", "seed2")
	var removeErr error
	var frozen2 bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, removeErr = s.Remove(ctx, a, Remove{SessionID: sessionID, ClientOpID: "fr-remove", ItemID: seed2.Item.ID, ExpectRevision: 1})
	}()
	go func() {
		defer wg.Done()
		frozen2 = freezeItemCAS(t, b, seed2.Item.ID)
	}()
	wg.Wait()
	require.True(t, (removeErr == nil) != frozen2, "exactly one of remove/freeze wins")
	if removeErr == nil {
		require.Equal(t, StateCanceled, itemState(t, a, seed2.Item.ID))
		require.Equal(t, int64(2), receiptCount(t, a, sessionID)) // seed-2 admit + remove
	} else {
		requireRefusal(t, removeErr, RefusalConflict, ReasonFrozen)
		require.Equal(t, StateLeased, itemState(t, a, seed2.Item.ID))
		require.Equal(t, int64(1), receiptCount(t, a, sessionID))
	}
}

// mutation: in ops.go editCapacity change `return reserve + credits, nil` to `return reserve + 0*credits, nil` -- the removal's usage would no longer be offset and the edit after the remove would be refused.
func TestQuotaAndDeleteCredit(t *testing.T) {
	quota := Quota{
		LifetimeMutations: 4,
		PendingItems:      8,
		EditRemoveReserve: 6,
		StagingBytes:      1 << 20,
		MaxAttachments:    2,
		StagedBlobExpiry:  10 * time.Minute,
	}
	s, a, _, sessionID := newQueueFixture(t, quota)
	ctx := t.Context()

	ra := admitOK(t, s, a, sessionID, "admit-a", "a")
	rb := admitOK(t, s, a, sessionID, "admit-b", "b")
	rc := admitOK(t, s, a, sessionID, "admit-c", "c")
	require.Equal(t, int64(3), receiptCount(t, a, sessionID))

	editOK(t, s, a, Edit{SessionID: sessionID, ClientOpID: "edit-a", ItemID: ra.Item.ID, ExpectRevision: 1, Content: "a2"})
	editOK(t, s, a, Edit{SessionID: sessionID, ClientOpID: "edit-b", ItemID: rb.Item.ID, ExpectRevision: 1, Content: "b2"})
	editOK(t, s, a, Edit{SessionID: sessionID, ClientOpID: "edit-c", ItemID: rc.Item.ID, ExpectRevision: 1, Content: "c2"})

	removeOK(t, s, a, Remove{SessionID: sessionID, ClientOpID: "remove-a", ItemID: ra.Item.ID, ExpectRevision: 2})
	require.Equal(t, int64(2), itemCount(t, a, sessionID, StatePending))

	// The removal's usage is offset by its deletion credit: this edit is
	// accepted at exactly the capacity boundary (sec.1.1).
	editOK(t, s, a, Edit{SessionID: sessionID, ClientOpID: "edit-b2", ItemID: rb.Item.ID, ExpectRevision: 2, Content: "b3"})

	removeOK(t, s, a, Remove{SessionID: sessionID, ClientOpID: "remove-b", ItemID: rb.Item.ID, ExpectRevision: 3})
	require.Equal(t, int64(1), itemCount(t, a, sessionID, StatePending))

	_, err := s.Edit(ctx, a, Edit{SessionID: sessionID, ClientOpID: "edit-c2", ItemID: rc.Item.ID, ExpectRevision: 2, Content: "c3"})
	requireRefusal(t, err, RefusalQuota, ReasonEditBudget)
	refusalsSoFar := receiptCount(t, a, sessionID)

	_, err = s.Admit(ctx, a, Admit{SessionID: sessionID, ClientOpID: "admit-d", Content: "d"})
	requireRefusal(t, err, RefusalQuota, ReasonLifetimeCap)
	require.Equal(t, refusalsSoFar, receiptCount(t, a, sessionID), "the refused admit wrote no receipt")

	// Removes draw on reserved capacity and are answered even when the
	// lifetime cap is exhausted (sec.1.1).
	removeOK(t, s, a, Remove{SessionID: sessionID, ClientOpID: "remove-c", ItemID: rc.Item.ID, ExpectRevision: 2})
	require.Equal(t, int64(0), itemCount(t, a, sessionID, StatePending))
	require.Equal(t, int64(3), itemCount(t, a, sessionID, StateCanceled))

	// 3 admits + 3 edits + edit-b2 + 3 removes = 10 accepted receipts; the
	// two refusals (edit_c2, admit_d) added none.
	require.Equal(t, int64(10), receiptCount(t, a, sessionID))
}

func TestRemoveFailedAndUncertain(t *testing.T) {
	// mutation: in web_queue.sql drop 'uncertain' from UpdateWebQueueItemRemoveCAS's state list and re-run sqlc generate.
	for _, state := range []string{"failed", "uncertain"} {
		s, a, _, sessionID := newQueueFixture(t, DefaultQuota())
		seed := admitOK(t, s, a, sessionID, "seed-1", "seed")
		setItemState(t, a, seed.Item.ID, state)

		_, err := s.Edit(t.Context(), a, Edit{SessionID: sessionID, ClientOpID: "e-1", ItemID: seed.Item.ID, ExpectRevision: 1, Content: "x"})
		requireRefusal(t, err, RefusalConflict, ReasonNotEditable)
		require.Equal(t, int64(1), receiptCount(t, a, sessionID))

		removeOK(t, s, a, Remove{SessionID: sessionID, ClientOpID: "r-1", ItemID: seed.Item.ID, ExpectRevision: 1})
		require.Equal(t, StateCanceled, itemState(t, a, seed.Item.ID))
		require.Equal(t, int64(2), itemRevision(t, a, seed.Item.ID))
		require.Equal(t, int64(2), receiptCount(t, a, sessionID))
	}
}

func TestEditRemoveRace(t *testing.T) {
	s, a, b, sessionID := newQueueFixture(t, DefaultQuota())
	seed := admitOK(t, s, a, sessionID, "seed-1", "seed")

	var editErr, removeErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, editErr = s.Edit(t.Context(), a, Edit{SessionID: sessionID, ClientOpID: "er-edit", ItemID: seed.Item.ID, ExpectRevision: 1, Content: "er"})
	}()
	go func() {
		defer wg.Done()
		_, removeErr = s.Remove(t.Context(), b, Remove{SessionID: sessionID, ClientOpID: "er-remove", ItemID: seed.Item.ID, ExpectRevision: 1})
	}()
	wg.Wait()

	// Both expect revision 1: exactly one wins, the loser writes nothing.
	require.True(t, (editErr == nil) != (removeErr == nil), "edit: %v, remove: %v", editErr, removeErr)
	require.Equal(t, int64(2), itemRevision(t, a, seed.Item.ID))
	require.Equal(t, int64(2), receiptCount(t, a, sessionID))
}

// mutation: in ops.go Edit's `n == 0` branch replace the classifyEdit failure return `return fail(err)` with `return Result{}, nil` -- the loser would answer as if accepted and the exactly-one-winner assertion fails.
func TestConflictReceiptUnpersisted(t *testing.T) {
	s, a, b, sessionID := newQueueFixture(t, DefaultQuota())
	ctx := t.Context()

	seed := admitOK(t, s, a, sessionID, "seed-1", "seed")
	itemID := seed.Item.ID

	out := make([]Result, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		out[0], errs[0] = s.Edit(ctx, a, Edit{SessionID: sessionID, ClientOpID: "race-a", ItemID: itemID, ExpectRevision: 1, Content: "ra"})
	}()
	go func() {
		defer wg.Done()
		out[1], errs[1] = s.Edit(ctx, b, Edit{SessionID: sessionID, ClientOpID: "race-b", ItemID: itemID, ExpectRevision: 1, Content: "rb"})
	}()
	wg.Wait()

	var loserOpID string
	winners := 0
	for i, err := range errs {
		if err == nil {
			winners++
			continue
		}
		requireRefusal(t, err, RefusalConflict, ReasonRevisionMismatch)
		if i == 0 {
			loserOpID = "race-a"
		} else {
			loserOpID = "race-b"
		}
	}
	require.Equal(t, 1, winners)
	require.NotEmpty(t, loserOpID)

	// Exactly the admit and the winner's edit persisted receipts; the
	// conflict wrote nothing (sec.1.1).
	require.Equal(t, int64(2), receiptCount(t, a, sessionID))
	require.Equal(t, int64(0), opReceiptCount(t, a, sessionID, loserOpID))
}

// mutation: in internal/store/db/sql/web_queue.sql change BumpWebQueueItemRetryCAS's `AND state IN ('failed', 'uncertain')` to `AND (state IN ('failed', 'uncertain') OR state = state)` and re-run sqlc generate -- a pending item would take the retry now that the Go pre-check is gone; it still compiles.
func TestRetryFreshIdentity(t *testing.T) {
	s, a, b, sessionID := newQueueFixture(t, DefaultQuota())
	ctx := t.Context()

	seed := admitOK(t, s, a, sessionID, "orig-1", "original")
	oldID := seed.Item.ID
	oldSeq := seed.Item.Seq
	failItem(t, a, oldID)

	retry := retryOK(t, s, a, Retry{SessionID: sessionID, ClientOpID: "retry-1", ItemID: oldID, ExpectRevision: 1})
	newID := retry.Item.ID
	require.NotEqual(t, oldID, newID)
	require.Equal(t, StatePending, retry.Item.State)
	require.Equal(t, int64(1), retry.Item.Revision)
	require.Equal(t, oldSeq+1, retry.Item.Seq)
	require.Equal(t, "original", retry.Item.Payload.Content)
	require.Equal(t, "", retry.Item.ExecutionID)
	require.Equal(t, int64(0), retry.Item.AttemptFence)
	require.Equal(t, "failed", itemState(t, a, oldID))
	require.Equal(t, int64(2), itemRevision(t, a, oldID))
	require.Equal(t, int64(2), receiptCount(t, a, sessionID))
	receipts, err := s.Receipts(ctx, a, sessionID, []string{"retry-1"})
	require.NoError(t, err)
	require.Len(t, receipts, 1)
	require.Equal(t, newID, receipts[0].ItemID)

	// Replay settles from the receipt: same new item, nothing new written.
	again, err := s.Retry(ctx, a, Retry{SessionID: sessionID, ClientOpID: "retry-1", ItemID: oldID, ExpectRevision: 1})
	require.NoError(t, err)
	require.Equal(t, newID, again.Item.ID)
	require.Equal(t, int64(2), receiptCount(t, a, sessionID))
	require.Equal(t, int64(2), itemRevision(t, a, oldID))
	require.Equal(t, int64(1), retryCount(t, a, sessionID, "retry-1"))

	// Stale CAS: the source moved to revision 2.
	_, err = s.Retry(ctx, a, Retry{SessionID: sessionID, ClientOpID: "retry-stale", ItemID: oldID, ExpectRevision: 1})
	ref := requireRefusal(t, err, RefusalConflict, ReasonRevisionMismatch)
	require.Equal(t, int64(2), ref.CurrentRevision)

	// A pending item is not retryable, and the refusal writes no receipt.
	fresh := admitOK(t, s, a, sessionID, "orig-2", "second")
	before := receiptCount(t, a, sessionID)
	_, err = s.Retry(ctx, a, Retry{SessionID: sessionID, ClientOpID: "retry-pending", ItemID: fresh.Item.ID, ExpectRevision: 1})
	requireRefusal(t, err, RefusalConflict, ReasonNotRetryable)
	require.Equal(t, before, receiptCount(t, a, sessionID))

	// Concurrent retries of one failed item: exactly one wins; the source
	// stays failed at expectRevision+1.
	seed3 := admitOK(t, s, a, sessionID, "orig-3", "third")
	failItem(t, a, seed3.Item.ID)
	out := make([]Result, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		out[0], errs[0] = s.Retry(ctx, a, Retry{SessionID: sessionID, ClientOpID: "retry-x", ItemID: seed3.Item.ID, ExpectRevision: 1})
	}()
	go func() {
		defer wg.Done()
		out[1], errs[1] = s.Retry(ctx, b, Retry{SessionID: sessionID, ClientOpID: "retry-y", ItemID: seed3.Item.ID, ExpectRevision: 1})
	}()
	wg.Wait()
	winners := 0
	var winnerID string
	for i, err := range errs {
		if err == nil {
			winners++
			winnerID = out[i].Item.ID
			continue
		}
		ref, ok := RefusalOf(err)
		require.True(t, ok)
		require.Equal(t, RefusalConflict, ref.Code)
	}
	require.Equal(t, 1, winners)
	require.Equal(t, StatePending, itemState(t, a, winnerID))
	require.Equal(t, StateFailed, itemState(t, a, seed3.Item.ID))
	require.Equal(t, int64(2), itemRevision(t, a, seed3.Item.ID))
}

// mutation: in snapshot.go snapshotPage delete the `if err := checkSession(ctx, q, sessionID); err != nil { return SnapshotPage{}, err }` block -- a deleted session would serve an empty page and this test fails.
func TestSessionNotFound(t *testing.T) {
	s, a, _, sessionID := newQueueFixture(t, DefaultQuota())
	admitOK(t, s, a, sessionID, "before-del", "gone soon")
	_, err := a.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = ?`, sessionID)
	require.NoError(t, err)

	// After the cascade every read and mutation answers typed not-found
	// instead of an empty queue (sec.4.5).
	_, err = s.Admit(t.Context(), a, Admit{SessionID: sessionID, ClientOpID: "post-del", Content: "x"})
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
	_, err = s.Edit(t.Context(), a, Edit{SessionID: sessionID, ClientOpID: "post-del", ItemID: "wq_x", ExpectRevision: 1, Content: "x"})
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
	_, err = s.Remove(t.Context(), a, Remove{SessionID: sessionID, ClientOpID: "post-del", ItemID: "wq_x", ExpectRevision: 1})
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
	_, err = s.Retry(t.Context(), a, Retry{SessionID: sessionID, ClientOpID: "post-del", ItemID: "wq_x", ExpectRevision: 1})
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
	_, err = s.Receipts(t.Context(), a, sessionID, []string{"before-del"})
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
	_, err = s.Snapshot(t.Context(), a, sessionID, SnapshotToken{}, 0)
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
	_, err = s.SnapshotDone(t.Context(), a, sessionID, SnapshotToken{}, 0)
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
	_, err = s.StageBlob(t.Context(), a, sessionID, Attachment{FileName: "x", MimeType: "text/plain", Data: []byte("x")})
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
	_, err = s.Collect(t.Context(), a, sessionID)
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)

	// A session that never existed reads the same.
	_, err = s.Snapshot(t.Context(), a, "sess-never", SnapshotToken{}, 0)
	requireRefusal(t, err, RefusalNotFound, ReasonSessionNotFound)
}
