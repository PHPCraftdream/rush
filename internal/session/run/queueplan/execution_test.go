package queueplan

// Branch 5 CI regression for the real Phase E executor
// (docs/plans/2026-12-26-web-server-queue-plan.md §§1.3, 2.2, 3.1–3.3,
// 4.2, 4.4, 4.6, 5.2, 6). Each test drives the production entry points --
// Promote (Phase P), Materialize (committed blobs to <dataDir>/attachments
// plus the joined prompt with the legacy suffixes), BeginExecution (the
// possibly-started marker and the one deterministic joined user transcript
// row in one transaction), SettleExecution (the persisted
// execution_outcome) and Reconcile (startup reconciliation, §3.2) -- and
// names the one-line mutation that breaks it.
//
// BeginExecution requires the actual leased rows a Promotion left behind;
// Reconcile's returned struct is treated opaquely and every assertion
// reads the persisted state machine, so the tests pin the schema contract
// rather than the report shape.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// execFixture is one migrated database, one session, the store, the
// dispatcher, the Phase E executor over a real message service and a
// real data directory, with the wire enabled for the test's duration.
type execFixture struct {
	store     *Store
	conn      *sql.DB
	handles   HandlesFunc
	dispatch  *Dispatcher
	exec      *Executor
	sessionID string
	dataDir   string
}

// pumpInstance is the fixture's pump instance id: production wiring always
// sets one, so the executor is built with WithPumpInstance and every
// BeginExecution verifies the pump row's lease owner against it.
const pumpInstance = "pump-exec-test"

func newExecFixture(t *testing.T) *execFixture {
	t.Helper()
	conn := openQueueWriter(t, filepath.Join(t.TempDir(), "execution.db"))
	sessionID := "sess-exec"
	seedQueueSession(t, conn, sessionID)
	store := NewStore(DefaultQuota())
	handles := func(ctx context.Context, sessionID string) (*sql.DB, func(), error) {
		return conn, func() {}, nil
	}
	dataDir := t.TempDir()
	exec := NewExecutor(store, handles,
		message.NewService(db.New(conn)),
		func() string { return dataDir },
		WithPumpInstance(pumpInstance))
	d := NewDispatcher(store, handles, nil, nil)
	SetWireEnabled(true)
	t.Cleanup(func() { SetWireEnabled(false) })
	return &execFixture{
		store: store, conn: conn, handles: handles, dispatch: d, exec: exec,
		sessionID: sessionID, dataDir: dataDir,
	}
}

// admitItem enqueues one text-only item and returns it.
func (f *execFixture) admitItem(t *testing.T, opID, content string) Item {
	t.Helper()
	res, err := f.store.Admit(t.Context(), f.conn, Admit{
		SessionID:  f.sessionID,
		ClientOpID: opID,
		Content:    content,
	})
	require.NoError(t, err)
	return res.Item
}

// itemState reads one item's (state, execution_id, attempt_fence,
// execution_outcome) straight from the schema.
func (f *execFixture) itemState(t *testing.T, itemID string) (string, string, int64, string) {
	t.Helper()
	var state, execID, outcome string
	var fence int64
	err := f.conn.QueryRowContext(t.Context(),
		`SELECT state, COALESCE(execution_id,''), COALESCE(attempt_fence,0), COALESCE(execution_outcome,'')
		 FROM web_queue_items WHERE id = ?`, itemID).
		Scan(&state, &execID, &fence, &outcome)
	require.NoError(t, err)
	return state, execID, fence, outcome
}

// pumpRows counts session_run_queue rows for one session.
func (f *execFixture) pumpRows(t *testing.T) int {
	t.Helper()
	n := 0
	err := f.conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM session_run_queue WHERE session_id = ?`, f.sessionID).
		Scan(&n)
	require.NoError(t, err)
	return n
}

// deletePumpRow removes one pump row (executor crash / acked-and-deleted).
func (f *execFixture) deletePumpRow(t *testing.T, executionID string) {
	t.Helper()
	_, err := f.conn.ExecContext(t.Context(),
		`DELETE FROM session_run_queue WHERE id = ?`, executionID)
	require.NoError(t, err)
}

// seedLiveLease makes the promotion's pump row a live, unexpired lease
// held by this fixture's pump instance -- the executor-side ownership
// BeginExecution verifies in the marker transaction.
func (f *execFixture) seedLiveLease(t *testing.T, executionID string) {
	t.Helper()
	res, err := f.conn.ExecContext(t.Context(),
		`UPDATE session_run_queue SET status = 'leased', leased_by = ?,
		 leased_at = strftime('%s','now'),
		 lease_expires_at = strftime('%s','now') + 600
		 WHERE id = ? AND session_id = ?`, pumpInstance, executionID, f.sessionID)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), n, "the promotion's pump row exists")
}

// expireLease ages the pump row's lease past its expiry without deleting
// it -- the restart path a crashed executor leaves behind.
func (f *execFixture) expireLease(t *testing.T, executionID string) {
	t.Helper()
	_, err := f.conn.ExecContext(t.Context(),
		`UPDATE session_run_queue SET lease_expires_at = strftime('%s','now') - 1
		 WHERE id = ? AND session_id = ?`, executionID, f.sessionID)
	require.NoError(t, err)
}

// userRows counts the user transcript rows of the session.
func (f *execFixture) userRows(t *testing.T) int {
	t.Helper()
	n := 0
	err := f.conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND role = 'user'`, f.sessionID).
		Scan(&n)
	require.NoError(t, err)
	return n
}

// hasMessageRow reports whether the deterministic per-execution row exists.
func (f *execFixture) hasMessageRow(t *testing.T, userMessageID string) bool {
	t.Helper()
	n := 0
	err := f.conn.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND id = ?`,
		f.sessionID, userMessageID).Scan(&n)
	require.NoError(t, err)
	return n == 1
}

// begin drives the Phase E boundary over a fresh promotion: the fixture
// seeds the live pump lease BeginExecution requires (status 'leased',
// unexpired, leased by this instance), then Materialize (attachment files
// + joined prompt with the legacy suffixes) then BeginExecution (marker +
// deterministic joined transcript row).
func (f *execFixture) begin(t *testing.T, p Promotion) (string, []message.Attachment, string) {
	t.Helper()
	f.seedLiveLease(t, p.ExecutionID)
	prompt, attachments, err := f.exec.Materialize(
		t.Context(), f.sessionID, p.ExecutionID, p.AttemptFence)
	require.NoError(t, err)
	userMessageID, err := f.exec.BeginExecution(
		t.Context(), f.sessionID, p.ExecutionID, p.AttemptFence, prompt, attachments)
	require.NoError(t, err)
	return prompt, attachments, userMessageID
}

// TestExecutionMarkerNeverReruns: BeginExecution's possibly-started marker
// is the point of no return (plan §2.2 Phase E) -- once it exists, nothing
// ever re-executes: a second BeginExecution on the marked execution aborts
// before the provider and leaves the rows executing (the first executor may
// still be live and owns the outcome; only Reconcile reclassifies, plan
// §3.2), and the dispatcher never re-promotes the items, not even after the
// pump row is deleted (plan §5.2 duplicate-after-ack, §6). BeginExecution
// requires the live pump lease the promotion left (status 'leased',
// unexpired, leased_by this instance); the fixture seeds it before every
// begin, and a foreign pump instance is refused.
//
// MUTATION: settling the execution uncertain inside BeginExecution's
// reentry branch (the SettleWebQueueExecution call before returning
// ErrWebExecutionAlreadyStarted) steals the live owner's unresolved outcome
// and this test fails on state==uncertain before any Reconcile.
func TestExecutionMarkerNeverReruns(t *testing.T) {
	f := newExecFixture(t)
	first := f.admitItem(t, "op-marker-1", "hello once")
	second := f.admitItem(t, "op-marker-2", "and again")

	p, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, []string{first.ID, second.ID}, p.ItemIDs)
	require.Equal(t, 1, f.pumpRows(t))

	prompt, _, userMessageID := f.begin(t, p)
	require.Equal(t, "hello once\n\nand again", prompt)
	require.Equal(t, WebUserMessageID(p.ExecutionID), userMessageID)
	require.True(t, f.hasMessageRow(t, userMessageID))
	require.Equal(t, 1, f.userRows(t))
	state, execID, fence, outcome := f.itemState(t, first.ID)
	require.Equal(t, StateExecuting, state)
	require.Equal(t, p.ExecutionID, execID)
	require.Equal(t, p.AttemptFence, fence)
	require.Empty(t, outcome, "no outcome while the turn runs")

	// A different pump instance does not own the lease: its re-entry is
	// refused as lease-lost even though the fence matches (executor-side
	// ownership is verified against leased_by).
	execForeign := NewExecutor(f.store, f.handles,
		message.NewService(db.New(f.conn)),
		func() string { return f.dataDir },
		WithPumpInstance("other-pump"))
	_, err = execForeign.BeginExecution(
		t.Context(), f.sessionID, p.ExecutionID, p.AttemptFence, prompt, nil)
	require.ErrorIs(t, err, ErrWebExecutionLeaseLost)

	// The existing marker aborts a re-entry before the provider: the typed
	// ErrWebExecutionAlreadyStarted, and the rows stay executing with no
	// outcome -- the reentry never settles; Reconcile does (plan §3.2).
	_, err = f.exec.BeginExecution(
		t.Context(), f.sessionID, p.ExecutionID, p.AttemptFence, prompt, nil)
	require.ErrorIs(t, err, ErrWebExecutionAlreadyStarted)
	require.Equal(t, 1, f.userRows(t), "no second joined row")
	state, execID, fence, outcome = f.itemState(t, first.ID)
	require.Equal(t, StateExecuting, state, "reentry leaves the marker state")
	require.Equal(t, p.ExecutionID, execID)
	require.Equal(t, p.AttemptFence, fence)
	require.Empty(t, outcome, "reentry never settles the live owner's outcome")

	// Reconcile reclassifies the marker without an outcome as uncertain
	// (plan §3.2) -- the settle happens here, never at the reentry. The
	// lease must die first: a live, unexpired lease is authoritative and
	// Reconcile would skip the group entirely (the contract
	// TestReconcileExecutingLiveLeaseUntouched pins) -- the crashed
	// executor's lease expires before reconciliation runs.
	f.expireLease(t, p.ExecutionID)
	_, err = f.exec.Reconcile(t.Context(), f.sessionID)
	require.NoError(t, err)
	state, _, _, outcome = f.itemState(t, first.ID)
	require.Equal(t, StateUncertain, state)
	require.Equal(t, string(OutcomeUncertain), outcome)

	// The executor acked and the pump row was deleted; the outcome remains.
	f.deletePumpRow(t, p.ExecutionID)
	_, promoted, err = f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.False(t, promoted, "marked items are never promoted again")
	require.Equal(t, 0, f.pumpRows(t), "no new pump row for marked items")
	require.Equal(t, 1, f.userRows(t), "exactly one joined row per execution")
}

// TestKnownOutcomeWinsOverPumpStatusAndDeletion: SettleExecution's
// persisted execution_outcome is independent of the generic pump ack
// (plan §2.2 Phase E, §3.2 reconcile step 4) -- a missing or stale pump
// row never un-settles a done item, and Reconcile leaves it settled.
//
// MUTATION: making Reconcile reclassify a done row whose pump row is gone
// back to pending (keying the settle decision on pump-row presence instead
// of execution_outcome) un-settles the item and this test fails.
func TestKnownOutcomeWinsOverPumpStatusAndDeletion(t *testing.T) {
	f := newExecFixture(t)
	item := f.admitItem(t, "op-settled", "settled text")

	p, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	_, _, _ = f.begin(t, p)

	n, err := f.exec.SettleExecution(t.Context(), f.sessionID, p.ExecutionID, "done", "")
	require.NoError(t, err)
	require.Equal(t, int64(1), n, "every marked item settles")

	// The pump row was acked and deleted; the outcome remains.
	f.deletePumpRow(t, p.ExecutionID)

	_, err = f.exec.Reconcile(t.Context(), f.sessionID)
	require.NoError(t, err)
	state, _, _, outcome := f.itemState(t, item.ID)
	require.Equal(t, StateDone, state)
	require.Equal(t, "done", outcome)

	// The dispatcher never re-eligibilizes a settled row either.
	_, promoted, err = f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.False(t, promoted)
	require.Equal(t, 0, f.pumpRows(t))

	// The receipt settles the replay with no CAS or state check (§3.1).
	res, err := f.store.Admit(t.Context(), f.conn, Admit{
		SessionID: f.sessionID, ClientOpID: "op-settled", Content: "settled text",
	})
	require.NoError(t, err)
	require.Equal(t, OutcomeAccepted, res.Receipt.Outcome)
	require.Equal(t, item.ID, res.Receipt.ItemID)
}

// TestNoMarkerLostLeaseRePromotes: pre-marker lease loss is retryable
// (plan §2.2 failure boundary ii, §3.3 pre-marker unfreeze) -- Reconcile
// unfreezes leased-without-marker rows to pending (the same accepted items
// and receipts preserved, the old execution id retired) and the next
// promotion allocates a fresh execution identity and fence (§3.1).
// No live lease is seeded: the pump row is deliberately deleted, the
// pre-marker missing-lease path Reconcile exists for.
//
// MUTATION: removing the UnfreezeWebQueueExecution call from Reconcile's
// pre-marker branch leaves the rows leased forever and this test fails
// with promoted=false on the second promotion.
func TestNoMarkerLostLeaseRePromotes(t *testing.T) {
	f := newExecFixture(t)
	first := f.admitItem(t, "op-lease-1", "survives the crash")
	second := f.admitItem(t, "op-lease-2", "with its neighbor")

	p1, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)

	// Executor crash before Phase E: leased rows, marker never written,
	// pump row lost with the process.
	f.deletePumpRow(t, p1.ExecutionID)

	_, err = f.exec.Reconcile(t.Context(), f.sessionID)
	require.NoError(t, err)
	for _, id := range []string{first.ID, second.ID} {
		state, execID, fence, _ := f.itemState(t, id)
		require.Equal(t, StatePending, state, "pre-marker rows unfreeze to pending")
		require.Empty(t, execID, "the old execution id retires")
		require.Zero(t, fence, "the stale fence is superseded")
	}

	p2, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted, "unfrozen rows re-promote on the next pass")
	require.Equal(t, []string{first.ID, second.ID}, p2.ItemIDs, "same accepted items")
	require.NotEqual(t, p1.ExecutionID, p2.ExecutionID, "fresh execution identity")
	require.NotEqual(t, p1.AttemptFence, p2.AttemptFence, "fence superseded")
	require.Equal(t, 1, f.pumpRows(t), "exactly one live pump row")

	// The receipts were never touched by the pre-marker path.
	receipts, err := f.store.Receipts(t.Context(), f.conn, f.sessionID,
		[]string{"op-lease-1", "op-lease-2"})
	require.NoError(t, err)
	require.Len(t, receipts, 2)
	for _, r := range receipts {
		require.Equal(t, OutcomeAccepted, r.Outcome)
	}
}

// TestMarkerWithoutTerminalOutcomeIsUncertain: a marker present but the
// turn outcome unrecorded reclassifies to `uncertain` on restart
// (plan §2.2 failure boundary iii, §3.2 "unknown -> uncertain") -- never a
// silent rerun, never an automatic retry, and the dispatcher must not
// re-promote it afterwards.
//
// MUTATION: reclassifying executing-without-outcome rows to pending
// (the retryable pre-marker bucket) in Reconcile makes the item re-promotable
// and this test fails with promoted=true and a recreated pump row.
func TestMarkerWithoutTerminalOutcomeIsUncertain(t *testing.T) {
	f := newExecFixture(t)
	item := f.admitItem(t, "op-uncertain", "outcome unknown")

	p, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	_, _, _ = f.begin(t, p)
	f.expireLease(t, p.ExecutionID)

	// Marker present, execution_outcome still NULL: the lease expired with
	// the crashed executor (pump row retained, lease dead).
	_, err = f.exec.Reconcile(t.Context(), f.sessionID)
	require.NoError(t, err)
	state, execID, fence, outcome := f.itemState(t, item.ID)
	require.Equal(t, StateUncertain, state, "unknown post-marker reclassifies uncertain")
	require.Equal(t, "uncertain", outcome)
	require.Equal(t, p.ExecutionID, execID, "the execution identity is retained")
	require.Equal(t, p.AttemptFence, fence)

	_, promoted, err = f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.False(t, promoted, "an uncertain row is never re-promoted")
	require.Equal(t, 1, f.pumpRows(t), "the expired pump row is never re-run or re-created")
	require.Equal(t, 1, f.userRows(t), "the joined row is the marker's residue")
}

// TestAttachmentOnlyBeginMaterializesByteIdentical: BeginExecution
// materializes every committed blob to <dataDir>/attachments/ (write path
// of agent.go's saveAttachmentToDisk) and the on-disk bytes are
// byte-identical to the admitted ones, in payload descriptor order
// (plan §4.2, §6 "attachment-only bytes check").
//
// MUTATION: writing the first attachment's bytes for every file in
// Materialize's blob loop (execution.go, the writeRename call site) makes
// every file identical to a.bin and this test fails on os.ReadFile equality.
func TestAttachmentOnlyBeginMaterializesByteIdentical(t *testing.T) {
	f := newExecFixture(t)
	attA := Attachment{
		FileName: "a.bin", MimeType: "application/octet-stream",
		Data: []byte{0x00, 0x01, 0x02, 0xFF},
	}
	attB := Attachment{
		FileName: "b.bin", MimeType: "application/octet-stream",
		Data: []byte("different bytes entirely"),
	}
	res, err := f.store.Admit(t.Context(), f.conn, Admit{
		SessionID: f.sessionID, ClientOpID: "op-att-only",
		Attachments: []Attachment{attA, attB},
	})
	require.NoError(t, err)
	require.Empty(t, res.Item.Payload.Content, "attachment-only item has no text")

	p, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)

	prompt, attachments, userMessageID := f.begin(t, p)
	require.Len(t, attachments, 2, "one materialized attachment per descriptor")
	require.Equal(t, WebUserMessageID(p.ExecutionID), userMessageID)

	// Byte identity on disk, order preserved, names intact.
	for i, att := range attachments {
		desc := res.Item.Payload.Attachments[i]
		require.Equal(t, desc.FileName, att.FileName, "attachment %d order", i)
		require.Equal(t, desc.MimeType, att.MimeType)
		require.FileExists(t, att.FilePath)
		require.True(t, strings.HasPrefix(att.FilePath,
			filepath.Join(f.dataDir, "attachments")), "under <dataDir>/attachments")
		got, err := os.ReadFile(att.FilePath)
		require.NoError(t, err)
		if i == 0 {
			require.Equal(t, attA.Data, got, "a.bin byte-identical")
		} else {
			require.Equal(t, attB.Data, got, "b.bin byte-identical")
		}
	}

	// The prompt path suffix exactly as agent.go appends it, per
	// attachment in descriptor order.
	require.Equal(t,
		"\n[Attached file: "+attachments[0].FilePath+"]\n[Attached file: "+attachments[1].FilePath+"]",
		prompt)
}

// TestMixedTextAndAttachmentsOrderedBytesAndSuffix: the ready-prefix
// aggregate preserves first-in order of joined text and ordered
// attachments (plan §4.4, §6 "mixed-text+attachment bytes check") --
// refs first, draft last -- and BeginExecution's prompt carries the joined
// text plus the materialized file suffix in the same order.
//
// MUTATION: reversing the refs-before-draft append order in Store.Send's
// fold scrambles the joined text and this test fails on prompt equality.
func TestMixedTextAndAttachmentsOrderedBytesAndSuffix(t *testing.T) {
	f := newExecFixture(t)
	r1 := f.admitItem(t, "op-mix-1", "first ref")
	r2 := f.admitItem(t, "op-mix-2", "second ref")

	// The refs' current revisions.
	rev1 := f.itemRevision(t, r1.ID)
	rev2 := f.itemRevision(t, r2.ID)

	att := Attachment{
		FileName: "draft.bin", MimeType: "text/plain",
		Data: []byte("draft attachment bytes"),
	}
	send, err := f.store.Send(t.Context(), f.conn, Send{
		SessionID:  f.sessionID,
		ClientOpID: "op-mix-send",
		Refs: []ItemRef{
			{ItemID: r1.ID, ExpectRevision: rev1},
			{ItemID: r2.ID, ExpectRevision: rev2},
		},
		Draft: Draft{Content: "the draft", Attachments: []Attachment{att}},
	})
	require.NoError(t, err)

	require.Equal(t,
		"first ref\n\nsecond ref\n\nthe draft",
		send.Item.Payload.Content, "first-in text order: refs then draft")

	p, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	require.Equal(t, []string{send.Item.ID}, p.ItemIDs)

	prompt, attachments, _ := f.begin(t, p)
	require.Len(t, attachments, 1)
	got, err := os.ReadFile(attachments[0].FilePath)
	require.NoError(t, err)
	require.Equal(t, att.Data, got, "draft bytes materialized byte-identical")
	require.Equal(t,
		"first ref\n\nsecond ref\n\nthe draft\n[Attached file: "+attachments[0].FilePath+"]",
		prompt, "joined text then the file-path suffix")
}

// TestReconcileLeavesLiveLeaseAlone: a leased group whose pump row still
// carries a live, unexpired lease belongs to another executor -- Reconcile
// never invalidates a valid lease (plan §3.2: the reconciliation races
// nothing; only a gone/expired/pending pump row unfreezes).
//
// MUTATION: in Reconcile's StateLeased branch change the live-lease guard
// `entry.Status == "leased" && entry.LeaseExpiresAt.Valid && entry.LeaseExpiresAt.Int64 > now`
// to the same `&& false` — the other executor's valid lease unfreezes and
// this test fails with state==pending and a deleted pump row.
func TestReconcileLeavesLiveLeaseAlone(t *testing.T) {
	f := newExecFixture(t)
	item := f.admitItem(t, "op-live-lease", "another executor owns this")

	p, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)

	// Make the pump row's lease live and unexpired.
	_, err = f.conn.ExecContext(t.Context(),
		`UPDATE session_run_queue SET status = 'leased', leased_by = 'other-executor',
		 leased_at = strftime('%s','now'), lease_expires_at = strftime('%s','now') + 600
		 WHERE id = ?`, p.ExecutionID)
	require.NoError(t, err)

	_, err = f.exec.Reconcile(t.Context(), f.sessionID)
	require.NoError(t, err)
	state, execID, fence, _ := f.itemState(t, item.ID)
	require.Equal(t, StateLeased, state, "a live lease is never invalidated")
	require.Equal(t, p.ExecutionID, execID)
	require.Equal(t, p.AttemptFence, fence)
	require.Equal(t, 1, f.pumpRows(t), "the leased pump row survives")

	// And the dispatcher's scan still stops at the leased row.
	_, promoted, err = f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.False(t, promoted)
}

// TestReconcileExecutingLiveLeaseUntouched: a post-marker (executing)
// execution whose pump row holds a LIVE, unexpired lease owned by another
// process is never settled by this process's reconciliation -- the live
// owner owns the outcome (plan §3.2 "never races a valid lease"). Only once
// the lease is dead does reconciliation classify it (uncertain: outcome
// unrecorded), never a rerun.
//
// MUTATION: in Reconcile's executing branch change the live-lease guard
// `entry.Status == "leased" && entry.LeaseExpiresAt.Valid && entry.LeaseExpiresAt.Int64 > now`
// to the same `&& false` — settling on the snapshot alone overwrites the
// live owner's unrecorded outcome with uncertain while it is still running.
func TestReconcileExecutingLiveLeaseUntouched(t *testing.T) {
	f := newExecFixture(t)
	item := f.admitItem(t, "op-live-exec", "someone else is mid-turn")

	p, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	_, _, userMessageID := f.begin(t, p)
	require.True(t, f.hasMessageRow(t, userMessageID))

	// The pump row's lease is live and unexpired, held by another executor.
	_, err = f.conn.ExecContext(t.Context(),
		`UPDATE session_run_queue SET status = 'leased', leased_by = 'other-executor',
		 leased_at = strftime('%s','now'), lease_expires_at = strftime('%s','now') + 600
		 WHERE id = ?`, p.ExecutionID)
	require.NoError(t, err)

	_, err = f.exec.Reconcile(t.Context(), f.sessionID)
	require.NoError(t, err)
	state, execID, fence, outcome := f.itemState(t, item.ID)
	require.Equal(t, StateExecuting, state, "a live owner's executing rows are never settled")
	require.Equal(t, p.ExecutionID, execID)
	require.Equal(t, p.AttemptFence, fence)
	require.Equal(t, "", outcome, "no outcome is written over a live owner")
	require.Equal(t, 1, f.pumpRows(t), "the live owner's pump row survives")
	require.Equal(t, 1, f.userRows(t), "exactly one joined row")

	// The lease dies with the crashed owner: only then does reconciliation
	// classify -- unrecorded outcome becomes uncertain, never a rerun.
	f.expireLease(t, p.ExecutionID)
	_, err = f.exec.Reconcile(t.Context(), f.sessionID)
	require.NoError(t, err)
	state, _, _, outcome = f.itemState(t, item.ID)
	require.Equal(t, StateUncertain, state)
	require.Equal(t, "uncertain", outcome)
	require.Equal(t, 1, f.userRows(t))
}

// itemRevision reads one item's current revision.
func (f *execFixture) itemRevision(t *testing.T, itemID string) int64 {
	t.Helper()
	state, _, _, _ := f.itemState(t, itemID)
	if state == "" {
		t.Fatalf("item %s missing", itemID)
	}
	var rev int64
	err := f.conn.QueryRowContext(t.Context(),
		`SELECT revision FROM web_queue_items WHERE id = ?`, itemID).Scan(&rev)
	require.NoError(t, err)
	return rev
}

// TestReconcileCountsFailedAttempts: a row the pump returned after a failed
// execution keeps its identity and its count until the attempts are spent, then
// the item fails with the reason; an expired lease is still re-promoted.
//
// MUTATION: failedAttempt returning false unfreezes the row on every scan, so
// the count starts again and the item is retried forever.
func TestReconcileCountsFailedAttempts(t *testing.T) {
	f := newExecFixture(t)
	item := f.admitItem(t, "op-attempts", "the provider is gone")
	p, promoted, err := f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	nacked := func(attempts int, reason string) {
		t.Helper()
		_, err := f.conn.ExecContext(t.Context(),
			`UPDATE session_run_queue SET status = 'pending', leased_by = NULL, attempts = ?, last_error = ? WHERE id = ?`,
			attempts, reason, p.ExecutionID)
		require.NoError(t, err)
		_, err = f.exec.Reconcile(t.Context(), f.sessionID)
		require.NoError(t, err)
	}

	nacked(runq.RunQueueMaxAttempts-1, "no such provider")
	state, execID, _, _ := f.itemState(t, item.ID)
	require.Equal(t, StateLeased, state)
	require.Equal(t, p.ExecutionID, execID, "the pump retries the same execution")
	require.Equal(t, 1, f.pumpRows(t))

	nacked(runq.RunQueueMaxAttempts-1, "lease_expired")
	state, _, _, _ = f.itemState(t, item.ID)
	require.Equal(t, StatePending, state, "a lost executor is still re-promoted")

	p, promoted, err = f.dispatch.Promote(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.True(t, promoted)
	nacked(runq.RunQueueMaxAttempts, "no such provider")
	state, _, _, _ = f.itemState(t, item.ID)
	require.Equal(t, StateFailed, state)
	require.Zero(t, f.pumpRows(t), "a spent execution leaves no row to run")
	var reason string
	require.NoError(t, f.conn.QueryRowContext(t.Context(), `SELECT last_error FROM web_queue_items WHERE id = ?`, item.ID).Scan(&reason))
	require.Equal(t, "no such provider", reason)
}
