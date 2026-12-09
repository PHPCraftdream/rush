package sessionbatch

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// batchOutboxReserve reserves a root with `children` task children (local
// copy of the pull-test helper that stayed behind in internal/session).
func batchOutboxReserve(t *testing.T, s *BatchStore, ctx context.Context, children int) BatchSnapshot {
	t.Helper()
	p := batchStoreTestReservation()
	p.Root.Children = nil
	for i := 0; i < children; i++ {
		p.Root.Children = append(p.Root.Children, batchStoreTestTask())
	}
	r, err := s.Reserve(ctx, p)
	require.NoError(t, err)
	return r.Snapshot
}

// batchDeliveryTestSettle projects a completed settled root with a persisted
// envelope, mimicking the R11B commit hook's settled write.
func batchDeliveryTestSettle(t *testing.T, s *BatchStore, ctx context.Context, snap BatchSnapshot, seq int64) {
	t.Helper()
	p := BatchRootProjection{Owner: "owner", Root: snap.Root.RootID}
	v := batchStoreTestUpdate(snap.Root.RootID, "completed")
	v.OutcomeState = "completed"
	v.ResponseEnvelope = batchStoreTestString(`{"state":"completed","code":"","summary":"done","details":{"answer":42}}`)
	v.ResponseEnvelopeRef = batchStoreTestString(snap.Root.RootID + "#7")
	p.Updates = append(p.Updates, v)
	require.NoError(t, s.Project(ctx, BatchProjection{Host: "host", Sequence: seq, Roots: []BatchRootProjection{p}}))
}

// Envelope loading for sync consumption: the settled jobbatch envelope is
// readable from the store; unsettled roots report ok=false, never an error.
func TestBatchDeliveryRootEnvelope(t *testing.T) {
	t.Parallel()
	s, _, ctx := batchStoreTestDB(t)
	snap := batchOutboxReserve(t, s, ctx, 1)
	_, ok, err := s.BatchDeliveryRootEnvelope(ctx, "owner", snap.Root.RootID)
	require.NoError(t, err)
	require.False(t, ok, "unsettled root has no envelope")
	batchDeliveryTestSettle(t, s, ctx, snap, 2)
	env, ok, err := s.BatchDeliveryRootEnvelope(ctx, "owner", snap.Root.RootID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "completed", env.State)
	require.Equal(t, "done", env.Summary)
	require.JSONEq(t, `{"answer":42}`, string(env.Details))
	require.Equal(t, snap.Root.RootID+"#7", env.Ref)
}

// Inline election via the typed wrapper: one winner, the loser gets won=false
// and inserts no history.
func TestBatchDeliveryElectInlineOnce(t *testing.T) {
	t.Parallel()
	s, _, ctx := batchStoreTestDB(t)
	m := message.NewService(db.New(s.writer))
	snap := batchOutboxReserve(t, s, ctx, 1)
	batchOutboxSettle(t, s, ctx, snap, 2, snap.Root.RootID)
	params := batchOutboxText("inline-answer")
	a, won, err := s.BatchDeliveryElectInline(ctx, m, "owner", snap.Root.RootID, params)
	require.NoError(t, err)
	require.True(t, won)
	require.NotEmpty(t, a.Msg.ID)
	// A second consumer loses: no duplicate delivery, no extra history.
	_, won, err = s.BatchDeliveryElectInline(ctx, m, "owner", snap.Root.RootID, params)
	require.NoError(t, err)
	require.False(t, won, "the second inline election must lose")
}

// Started election via the typed wrapper: one winner, losers get won=false.
func TestBatchDeliveryElectStartedOnce(t *testing.T) {
	t.Parallel()
	s, _, ctx := batchStoreTestDB(t)
	m := message.NewService(db.New(s.writer))
	snap := batchOutboxReserve(t, s, ctx, 1)
	_, won, err := s.BatchDeliveryElectStarted(ctx, m, "owner", snap.Root.RootID, batchOutboxText("started"))
	require.NoError(t, err)
	require.True(t, won)
	_, won, err = s.BatchDeliveryElectStarted(ctx, m, "owner", snap.Root.RootID, batchOutboxText("started"))
	require.NoError(t, err)
	require.False(t, won)
}

// ---- #347 notify replay ----

// batchReplayDump serializes every row of the durable batch state in stable
// primary-key order (batch_nodes by root_id, node_id per its composite
// uniqueness; batch_runner_checkpoints by its (host_id, runner_id) PRIMARY
// KEY; messages by id TEXT PRIMARY KEY), incl. all outbox/announcement/notice
// columns, so slice equality represents byte-identical table state.
func batchReplayDump(ctx context.Context, t *testing.T, conn *sql.DB) []string {
	t.Helper()
	var out []string
	for _, spec := range []struct{ table, orderBy string }{
		{"batch_nodes", " ORDER BY root_id, node_id"},
		{"batch_runner_checkpoints", " ORDER BY host_id, runner_id"},
		{"messages", " ORDER BY id"},
	} {
		func() {
			rows, err := conn.QueryContext(ctx, "SELECT * FROM "+spec.table+spec.orderBy)
			require.NoError(t, err)
			defer rows.Close()
			cols, err := rows.Columns()
			require.NoError(t, err)
			for rows.Next() {
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				require.NoError(t, rows.Scan(ptrs...))
				out = append(out, fmt.Sprint(vals))
			}
			require.NoError(t, rows.Err())
		}()
	}
	return out
}

// batchReplaySelect runs one notices-only root projection directly through
// batchProjectRoot (no sequence advance, no checkpoint), the exact replay
// surface a retried runner Reserve/Project hits.
func batchReplaySelect(ctx context.Context, t *testing.T, s *BatchStore, host, runner, root string, sequence int64, notices ...db.SelectBatchNodeNoticeParams) error {
	t.Helper()
	q, err := db.PdaBatchWriterQueries(ctx, s.writer)
	require.NoError(t, err)
	return batchProjectRoot(ctx, q, host, runner, BatchRootProjection{Owner: "owner", Root: root, Notices: notices}, sequence, false)
}

// batchReplaySetup reserves a one-item root, settles root and child as
// failed at sequence 2 and selects the child notice at sequence 2: the exact
// pre-replay state a replayed projection would find.
func batchReplaySetup(ctx context.Context, t *testing.T, s *BatchStore) (root, child string) {
	t.Helper()
	root = batchTerminalTestReserve(t, s, ctx, "", 0)
	child = root + ".1"
	batchTerminalTestProject(t, s, ctx, root, "runner", 2, batchTerminalTestSettledRoot(root), batchTerminalTestStartRejectedTask(child))
	require.NoError(t, batchReplaySelect(ctx, t, s, "host", "runner", root, 2, batchStoreTestNotice(child)))
	return root, child
}

// batchReplayPullDone drives the REAL pulled-delivery identity: announces the
// root via BatchAnnounceStarted and consumes the pending notice through
// BatchPullNotices, so the child row carries delivery 'done' AND a real
// notice_message_id (the delivery identity BatchOutboxNameMessage binds)
// before the replay.
func batchReplayPullDone(ctx context.Context, t *testing.T, s *BatchStore, conn *sql.DB, root, child string) {
	t.Helper()
	m := message.NewService(db.New(conn))
	_, err := s.BatchAnnounceStarted(ctx, m, "owner", root, batchOutboxText("started"))
	require.NoError(t, err)
	pulled, err := s.BatchPullNotices(ctx, m, "owner", batchOutboxParams)
	require.NoError(t, err)
	require.Len(t, pulled, 1, "the selected pending notice must be pulled exactly once")
	require.Equal(t, child, pulled[0].NodeID)
	sel, err := db.New(conn).GetBatchNode(ctx, db.GetBatchNodeParams{RootID: root, NodeID: child, OwnerSessionID: "owner"})
	require.NoError(t, err)
	require.Equal(t, "done", sel.Delivery)
	require.NotEmpty(t, sel.NoticeMessageID.String, "the pulled notice must carry its real delivery message identity")
}

// Decision table (#347), no-op half: ONLY the exact (node, notice tuple,
// projection sequence, host, runner) already stored is replayed, with
// delivery 'pending' or 'done' and wake equal or wake-latched to 0 - and
// the replay must leave every table row byte-identical. The replay input has
// NO message-identity field: SelectBatchNodeNotice and the replay check
// compare no notice_message_id, so a populated real delivery identity
// (bound by BatchOutboxNameMessage during the pull) is legitimately part of
// the accepted done state; message-identity MISMATCH is therefore not
// representable as replay input - wrong host/runner/sequence are the
// identity-conflict cases (see the conflicts test).
func TestBatchNoticeReplayExactTupleIsNoOp(t *testing.T) {
	t.Parallel()
	setCol := func(col, val string) func(context.Context, *testing.T, *BatchStore, *sql.DB, string, string) {
		return func(ctx context.Context, t *testing.T, _ *BatchStore, conn *sql.DB, _, _ string) {
			_, err := conn.ExecContext(ctx, "UPDATE batch_nodes SET "+col+"="+val+" WHERE node_id != root_id")
			require.NoError(t, err)
		}
	}
	cases := []struct {
		name   string
		mutate func(context.Context, *testing.T, *BatchStore, *sql.DB, string, string)
	}{
		{name: "noOp/pendingDeliveryWake1"},
		{name: "noOp/pulledDoneDeliveryWake1", mutate: batchReplayPullDone},
		{name: "noOp/pendingDeliveryWakeLatched0", mutate: setCol("wake", "0")},
		{name: "noOp/pulledDoneDeliveryWakeLatched0", mutate: func(ctx context.Context, t *testing.T, s *BatchStore, conn *sql.DB, root, child string) {
			batchReplayPullDone(ctx, t, s, conn, root, child)
			_, err := conn.ExecContext(ctx, "UPDATE batch_nodes SET wake=0 WHERE node_id != root_id")
			require.NoError(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, conn, ctx := batchStoreTestDB(t)
			root, _ := batchReplaySetup(ctx, t, s)
			if tc.mutate != nil {
				tc.mutate(ctx, t, s, conn, root, root+".1")
			}
			before := batchReplayDump(ctx, t, conn)
			require.NoError(t, batchReplaySelect(ctx, t, s, "host", "runner", root, 2, batchStoreTestNotice(root+".1")))
			require.Equal(t, before, batchReplayDump(ctx, t, conn), "exact replay must not change any row, sequence, wake or delivery identity")
		})
	}
}

// Decision table (#347), conflict half: everything except the exact tuple
// replay stays session.ErrBatchProjectionConflict, and a missing node row
// must surface as that conflict, never as sql.ErrNoRows.
func TestBatchNoticeReplayMismatchesStayConflicts(t *testing.T) {
	t.Parallel()
	notice := func(mut func(*db.SelectBatchNodeNoticeParams)) db.SelectBatchNodeNoticeParams {
		v := batchStoreTestNotice("PLACEHOLDER")
		if mut != nil {
			mut(&v)
		}
		return v
	}
	cases := []struct {
		name   string
		mutate func(context.Context, *testing.T, *sql.DB)
		other  bool // reserve a second, unselected root to address
		host   string
		runner string
		seq    int64
		notice db.SelectBatchNodeNoticeParams
	}{
		{name: "conflict/noticeForUnselectedSiblingNode", mutate: func(ctx context.Context, t *testing.T, conn *sql.DB) {
			// De-select the sibling first: a terminal unselected node would
			// accept a FRESH selection, so make the root live.
			_, err := conn.ExecContext(ctx, "UPDATE batch_nodes SET state='running', outcome_state='', outcome_code='', outcome_summary='' WHERE node_id = root_id")
			require.NoError(t, err)
		}, notice: notice(func(v *db.SelectBatchNodeNoticeParams) { v.NodeID = "ROOT" })},
		{name: "conflict/noticeStateMismatch", notice: notice(func(v *db.SelectBatchNodeNoticeParams) { v.NoticeState = batchStoreTestString("cancelled") })},
		{name: "conflict/noticeOrdinalMismatch", notice: notice(func(v *db.SelectBatchNodeNoticeParams) { v.NoticeOrdinal = sql.NullInt64{Int64: 3, Valid: true} })},
		{name: "conflict/noticeCounterMismatch", notice: notice(func(v *db.SelectBatchNodeNoticeParams) { v.NoticeCompleted = 2 })},
		{name: "conflict/invalidDeliveryVoid", mutate: func(ctx context.Context, t *testing.T, conn *sql.DB) {
			_, err := conn.ExecContext(ctx, "UPDATE batch_nodes SET delivery='void' WHERE node_id != root_id")
			require.NoError(t, err)
		}, notice: notice(nil)},
		{name: "conflict/rowSelectedByAnotherProjectionSequence", seq: 3, notice: notice(nil)},
		{name: "conflict/wrongHostIdentity", host: "other", notice: notice(nil)},
		{name: "conflict/wrongRunnerIdentity", runner: "other", notice: notice(nil)},
		{
			name: "conflict/noticeForUnselectedNodeOfAnotherRoot",
			// Cross-root identity: the replay addresses a different, real
			// root projection whose node is terminal-eligible but never
			// selected by THIS projection - no row is written, the mismatch
			// conflicts. (root_id/owner_session_id are equality keys of both
			// the select and the replay row read; a fully phantom root/owner
			// dies earlier at batchProjectRoot's own root-fence read.)
			other: true, notice: notice(func(v *db.SelectBatchNodeNoticeParams) { v.NodeID = "OTHER" }),
		},
		{name: "conflict/missingNodeRow", notice: notice(func(v *db.SelectBatchNodeNoticeParams) { v.NodeID = "GONE" })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, conn, ctx := batchStoreTestDB(t)
			root, child := batchReplaySetup(ctx, t, s)
			if tc.mutate != nil {
				tc.mutate(ctx, t, conn)
			}
			v := tc.notice
			if v.NodeID == "PLACEHOLDER" {
				v.NodeID = child // a REAL selected node, so the tuple comparison (not the missing-row branch) decides
			}
			if v.NodeID == "ROOT" {
				v.NodeID = root
			}
			if v.NodeID == "GONE" {
				v.NodeID = root + ".99"
			}
			replayRoot := root
			if tc.other {
				submit2 := batchStoreTestReservation()
				submit2.RootID = "other-root" // second live root, its task stays unselected
				_, err := s.ReserveIdentity(ctx, submit2)
				require.NoError(t, err)
				replayRoot = "other-root"
				v.NodeID = "other-root.1"
			}
			before := batchReplayDump(ctx, t, conn)
			host, runner, seq := tc.host, tc.runner, tc.seq
			if host == "" {
				host = "host"
			}
			if runner == "" {
				runner = "runner"
			}
			if seq == 0 {
				seq = 2
			}
			err := batchReplaySelect(ctx, t, s, host, runner, replayRoot, seq, v)
			require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
			require.NotErrorIs(t, err, sql.ErrNoRows, "a missing node row must not leak sql.ErrNoRows")
			require.Equal(t, before, batchReplayDump(ctx, t, conn), "a refused replay must write nothing")
		})
	}
}

// Decision table (#347), late-failure half: a replay no-op followed by a
// conflicting notice inside one projection rolls the ALREADY WRITTEN updates
// (and the sequence advance on the public Project path) back - no partial
// projection ever survives.
func TestBatchNoticeReplayLateFailureRollsBackWholeProjection(t *testing.T) {
	t.Parallel()
	s, conn, ctx := batchStoreTestDB(t)
	// Direct batchProjectRoot inside a REAL transaction, with a projection
	// whose UPDATE target sits BELOW the projection sequence (fresh child
	// late-root.2 at projection_sequence 1) while the SELECTED notice node
	// (late-root.1, settled at sequence 2) is the exact sequence-2 replay:
	// the update is issued, the replay notice no-ops, then the missing node
	// notice fails the projection - the tx is rolled back and the update
	// must vanish.
	p := batchStoreTestReservation()
	p.RunnerID = "runner"
	p.RootID = "late-root" // two task children: late-root.1 and late-root.2
	_, err := s.ReserveIdentity(ctx, p)
	require.NoError(t, err)
	batchTerminalTestProject(t, s, ctx, "late-root", "runner", 2, batchTerminalTestSettledRoot("late-root"), batchTerminalTestStartRejectedTask("late-root.1"))
	require.NoError(t, batchReplaySelect(ctx, t, s, "host", "runner", "late-root", 2, batchStoreTestNotice("late-root.1")))
	before := batchReplayDump(ctx, t, conn)
	tx, err := s.writer.BeginTx(ctx, nil)
	require.NoError(t, err)
	q := db.PdaBatchTxQueries(ctx, s.writer, tx)
	stop := batchTerminalTestStopped("late-root.2")
	stop.ControlState = "none"
	err = batchProjectRoot(ctx, q, "host", "runner", BatchRootProjection{
		Owner: "owner", Root: "late-root",
		Updates: []db.ProjectBatchNodeParams{stop},
		Notices: []db.SelectBatchNodeNoticeParams{batchStoreTestNotice("late-root.1"), batchStoreTestNotice("late-root.99")},
	}, 2, false)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	require.NoError(t, tx.Rollback())
	require.Equal(t, before, batchReplayDump(ctx, t, conn), "the late failure must roll the update back")
	// Public Project path: a stale-sequence notice conflicts AFTER the
	// sequence advance and update writes; the whole transaction (update,
	// sequence, outbox) rolls back.
	root2, child2 := batchReplaySetup(ctx, t, s)
	before2 := batchReplayDump(ctx, t, conn)
	stopped2 := batchTerminalTestStopped(child2)
	stopped2.ControlState = "none"
	err = s.Project(ctx, BatchProjection{Host: "host", RunnerID: "runner", Sequence: 3, Roots: []BatchRootProjection{{
		Owner: "owner", Root: root2,
		Updates: []db.ProjectBatchNodeParams{stopped2},
		Notices: []db.SelectBatchNodeNoticeParams{batchStoreTestNotice(child2)},
	}}})
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	require.Equal(t, before2, batchReplayDump(ctx, t, conn), "the public projection must roll updates, sequence and outbox back")
}

// Identical Submit replay through the PUBLIC reservation path: the same
// (owner, tool call, hash, root id, sequence) reservation with the SAME
// notice re-enters ReserveIdentity, attaches to the live root and re-projects
// the already-selected notice - the exact replay no-op (#347). The store must
// stay byte-identical (no rows, sequence, wake or delivery identity change).
func TestBatchNoticeSubmitReplayViaReserveIsNoOp(t *testing.T) {
	t.Parallel()
	s, conn, ctx := batchStoreTestDB(t)
	submit := batchStoreTestReservation()
	submit.RunnerID = "runner"
	submit.RootID = "replay-root"
	submit.Root.Children = []BatchReservationNode{func() BatchReservationNode {
		c := batchStoreTestTask()
		c.Values.State = "failed" // terminal: selectable at reservation time
		return c
	}()}
	submit.Notices = []db.SelectBatchNodeNoticeParams{batchStoreTestNotice("replay-root.1")}
	// Identical (host, runner, sequence) checkpoint on BOTH submits: the
	// replay's upsert is fenced by `excluded.sequence > stored.sequence`, so
	// the identical checkpoint must be a zero-row attach no-op.
	checkpoint := db.UpdateBatchRunnerCheckpointParams{HostID: "host", RunnerID: "runner", Sequence: 1, EventType: "submit", Final: 0, UpdatedAt: 1}
	submit.Checkpoint = &checkpoint
	r1, err := s.ReserveIdentity(ctx, submit)
	require.NoError(t, err)
	require.False(t, r1.Attached)
	// The first Submit selected the notice (delivery 'pending', wake 1,
	// notice_sequence = sequence 1).
	sel, err := db.New(s.writer).GetBatchNode(ctx, db.GetBatchNodeParams{RootID: "replay-root", NodeID: "replay-root.1", OwnerSessionID: "owner"})
	require.NoError(t, err)
	require.Equal(t, int64(1), sel.NoticeSelected)
	require.Equal(t, "pending", sel.Delivery)
	before := batchReplayDump(ctx, t, conn)
	r2, err := s.ReserveIdentity(ctx, submit)
	require.NoError(t, err)
	require.True(t, r2.Attached, "the identical Submit must attach to the live root")
	require.Equal(t, "replay-root", r2.Snapshot.Root.RootID)
	var stored db.BatchRunnerCheckpoint
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT host_id, runner_id, sequence, event_type, final, created_at, updated_at FROM batch_runner_checkpoints").Scan(&stored.HostID, &stored.RunnerID, &stored.Sequence, &stored.EventType, &stored.Final, &stored.CreatedAt, &stored.UpdatedAt))
	require.Equal(t, int64(1), stored.Sequence)
	require.Equal(t, int64(1), stored.UpdatedAt, "the replayed checkpoint must not have been rewritten")
	require.Equal(t, before, batchReplayDump(ctx, t, conn), "the identical Submit replay must not change any row, sequence, wake or delivery identity")
}
