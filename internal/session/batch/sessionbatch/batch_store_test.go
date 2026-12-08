package sessionbatch

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	session "github.com/PHPCraftdream/rush/internal/session/service"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// seedSession: copied byte-for-byte from the root package
// (finalization_facts_hostsupport_test.go) so the writer tests below can seed
// the owner session without crossing the package boundary.
func seedSession(ctx context.Context, q *db.Queries, id string) error {
	_, err := q.CreateSession(ctx, db.CreateSessionParams{ID: id, Title: id})
	return err
}

func TestBatchReservationLateDBFailureIsAtomic(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	p := batchStoreTestReservation()
	p.Root.Children[1].Values.State = "invalid"
	_, err := s.Reserve(ctx, p)
	require.ErrorContains(t, err, "CHECK constraint")
	var count int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM batch_nodes").Scan(&count))
	require.Zero(t, count)
	batchStoreTestReserve(t, s, ctx)
}

func TestBatchLiveAttachMismatchAndUniqueRoot(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	first := batchStoreTestReserve(t, s, ctx)
	_, err := uuid.Parse(first.Root.RootID)
	require.NoError(t, err)
	require.Equal(t, first.Root.RootID+".1", first.Nodes[1].NodeID)
	var wg sync.WaitGroup
	results := make(chan BatchReservationResult, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r, e := s.Reserve(ctx, batchStoreTestReservation()); results <- r; errs <- e }()
	}
	wg.Wait()
	close(results)
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
	for r := range results {
		require.True(t, r.Attached)
		require.Equal(t, first.Root.RootID, r.Snapshot.Root.RootID)
	}
	p := batchStoreTestReservation()
	p.InputHash = "different"
	_, err = s.Reserve(ctx, p)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	for _, state := range []string{"pending", "starting", "running", "cancelling"} {
		_, err = conn.ExecContext(ctx, "UPDATE batch_nodes SET state=? WHERE node_id=?", state, first.Root.NodeID)
		require.NoError(t, err)
		r, e := s.Reserve(ctx, batchStoreTestReservation())
		require.NoError(t, e)
		require.True(t, r.Attached)
	}
	var count int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM batch_nodes WHERE node_id=root_id").Scan(&count))
	require.Equal(t, 1, count)
	// Bypass attachment to pin the database's unique-live index.
	_, err = conn.ExecContext(ctx, `INSERT INTO batch_nodes (node_id,root_id,owner_session_id,host_id,ordinal,kind,tool_call_id,input_hash,mode,state,created_at,updated_at) VALUES ('other','other','owner','host',0,'batch','call','hash','parallel','pending',1,1)`)
	require.Error(t, err)
	_, err = conn.ExecContext(ctx, "UPDATE batch_nodes SET state='completed' WHERE node_id=?", first.Root.NodeID)
	require.NoError(t, err)
	fresh, e := s.Reserve(ctx, batchStoreTestReservation())
	require.NoError(t, e)
	require.False(t, fresh.Attached)
	require.NotEqual(t, first.Root.RootID, fresh.Snapshot.Root.RootID)
}

func TestBatchTenStatesRoundTrip(t *testing.T) {
	s, _, ctx := batchStoreTestDB(t)
	snap := batchStoreTestReserve(t, s, ctx)
	for i, state := range []string{"pending", "starting", "running", "cancelling", "completed", "failed", "cancelled", "timed_out", "interrupted", "skipped"} {
		seq := int64(i + 1)
		p := BatchProjection{Host: "host", Sequence: seq + 1, Roots: []BatchRootProjection{{Owner: "owner", Root: snap.Root.RootID, Updates: []db.ProjectBatchNodeParams{batchStoreTestUpdate(snap.Root.NodeID, state)}}}}
		require.NoError(t, s.Project(ctx, p))
		got, e := s.Read(ctx, "owner", snap.Root.RootID)
		require.NoError(t, e)
		require.Equal(t, state, got.Root.State)
		require.Equal(t, seq+1, got.Root.RootSequence)
		require.Equal(t, got.Root, got.Nodes[0])
	}
	before, err := s.Read(ctx, "owner", snap.Root.RootID)
	require.NoError(t, err)
	p := BatchProjection{Host: "host", Sequence: 12, Roots: []BatchRootProjection{{Owner: "owner", Root: snap.Root.RootID, Updates: []db.ProjectBatchNodeParams{batchStoreTestUpdate(snap.Root.NodeID, "unknown")}}}}
	require.ErrorContains(t, s.Project(ctx, p), "CHECK constraint")
	after, err := s.Read(ctx, "owner", snap.Root.RootID)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestBatchProjectionLateFailureRollsBackUpdatesSequenceAndOutbox(t *testing.T) {
	s, _, ctx := batchStoreTestDB(t)
	snap := batchStoreTestReserve(t, s, ctx)
	leaf := snap.Nodes[1].NodeID
	p := BatchProjection{Host: "host", Sequence: 9, Roots: []BatchRootProjection{{Owner: "owner", Root: snap.Root.RootID, Updates: []db.ProjectBatchNodeParams{batchStoreTestUpdate(leaf, "completed")}, Notices: []db.SelectBatchNodeNoticeParams{batchStoreTestNotice(leaf), batchStoreTestNotice("missing")}}}}
	require.ErrorIs(t, s.Project(ctx, p), session.ErrBatchProjectionConflict)
	got, e := s.Read(ctx, "owner", snap.Root.RootID)
	require.NoError(t, e)
	require.Equal(t, snap, got)
	p.Roots[0].Notices = nil
	p.Roots[0].Updates = append(p.Roots[0].Updates, batchStoreTestUpdate("missing", "completed"))
	require.ErrorIs(t, s.Project(ctx, p), session.ErrBatchProjectionConflict)
	got, e = s.Read(ctx, "owner", snap.Root.RootID)
	require.NoError(t, e)
	require.Equal(t, snap, got)
	p.Roots[0].Updates = p.Roots[0].Updates[:1]
	p.Roots[0].Notices = []db.SelectBatchNodeNoticeParams{batchStoreTestNotice(leaf)}
	require.NoError(t, s.Project(ctx, p))
	got, e = s.Read(ctx, "owner", snap.Root.RootID)
	require.NoError(t, e)
	require.Equal(t, int64(9), got.Root.RootSequence)
	require.Equal(t, int64(1), got.Nodes[1].NoticeSelected)
	require.Equal(t, "pending", got.Nodes[1].Delivery)
	require.Zero(t, got.Root.Announced)
	require.ErrorIs(t, s.Project(ctx, p), session.ErrBatchProjectionConflict)
}

func TestBatchAddReservationsAndStaleIdentity(t *testing.T) {
	s, _, ctx := batchStoreTestDB(t)
	snap := batchStoreTestReserve(t, s, ctx)
	p := BatchProjection{Host: "wrong", Sequence: 4, Roots: []BatchRootProjection{{Owner: "owner", Root: snap.Root.RootID, Additions: []BatchAddition{{Parent: snap.Root.NodeID, Ordinal: 3, Node: batchStoreTestTask()}}}}}
	require.ErrorIs(t, s.Project(ctx, p), session.ErrBatchProjectionConflict)
	p.Host = "host"
	p.Roots[0].Root = "old-root"
	require.ErrorIs(t, s.Project(ctx, p), session.ErrBatchProjectionConflict)
	p.Roots[0].Root = snap.Root.RootID
	p.Roots[0].Additions = append(p.Roots[0].Additions, BatchAddition{Parent: snap.Root.NodeID, Ordinal: 4, Node: batchStoreTestTask()})
	p.Roots[0].Additions[1].Node.Values.State = "invalid"
	require.Error(t, s.Project(ctx, p))
	got, e := s.Read(ctx, "owner", p.Roots[0].Root)
	require.NoError(t, e)
	require.Equal(t, snap, got)
	p.Roots[0].Additions = p.Roots[0].Additions[:1]
	require.NoError(t, s.Project(ctx, p))
	got, e = s.Read(ctx, "owner", p.Roots[0].Root)
	require.NoError(t, e)
	require.Len(t, got.Nodes, 4)
	require.Equal(t, p.Roots[0].Root+".3", got.Nodes[3].NodeID)
	live, e := s.LiveRootsForHost(ctx, "host")
	require.NoError(t, e)
	require.Len(t, live, 1)
	live, e = s.LiveRootsForHost(ctx, "wrong")
	require.NoError(t, e)
	require.Empty(t, live)
}

func batchStoreTestCrossRoot(t *testing.T) (*BatchStore, context.Context, BatchSnapshot, BatchSnapshot, BatchProjection) {
	t.Helper()
	s, conn, ctx := batchStoreTestDB(t)
	require.NoError(t, seedSession(ctx, db.New(conn), "other-owner"))
	a := batchStoreTestReserve(t, s, ctx)
	r := batchStoreTestReservation()
	r.Owner, r.Sequence = "other-owner", 4
	reserved, err := s.Reserve(ctx, r)
	require.NoError(t, err)
	b := reserved.Snapshot
	p := BatchProjection{Host: "host", Sequence: 9, Roots: []BatchRootProjection{
		{Owner: "owner", Root: a.Root.RootID, Updates: []db.ProjectBatchNodeParams{batchStoreTestUpdate(a.Root.NodeID, "completed"), batchStoreTestUpdate(a.Nodes[1].NodeID, "completed"), batchStoreTestUpdate(a.Nodes[2].NodeID, "completed")}, Notices: []db.SelectBatchNodeNoticeParams{batchStoreTestNotice(a.Nodes[1].NodeID)}},
		{Owner: "other-owner", Root: b.Root.RootID, Updates: []db.ProjectBatchNodeParams{batchStoreTestUpdate(b.Root.NodeID, "running"), batchStoreTestUpdate(b.Nodes[1].NodeID, "starting")}},
	}}
	p.Roots[1].Updates[1].Token, p.Roots[1].Updates[1].Attempts = 1, 1
	return s, ctx, a, b, p
}

func TestBatchCrossRootSettleAndAdmit(t *testing.T) {
	s, ctx, a, b, p := batchStoreTestCrossRoot(t)
	require.NoError(t, s.Project(ctx, p))
	gotA, err := s.Read(ctx, "owner", a.Root.RootID)
	require.NoError(t, err)
	gotB, err := s.Read(ctx, "other-owner", b.Root.RootID)
	require.NoError(t, err)
	require.Equal(t, "completed", gotA.Root.State)
	for _, node := range gotA.Nodes {
		require.Equal(t, "completed", node.State)
		require.Equal(t, int64(9), node.ProjectionSequence)
	}
	require.Equal(t, int64(9), gotA.Root.RootSequence)
	require.Equal(t, int64(1), gotA.Nodes[1].NoticeSelected)
	require.Equal(t, int64(9), gotA.Nodes[1].NoticeSequence.Int64)
	require.Equal(t, "pending", gotA.Nodes[1].Delivery)
	require.Equal(t, int64(1), gotA.Nodes[1].Wake)
	require.Equal(t, "running", gotB.Root.State)
	require.Equal(t, "starting", gotB.Nodes[1].State)
	require.Equal(t, int64(1), gotB.Nodes[1].Token)
	require.Equal(t, int64(1), gotB.Nodes[1].Attempts)
	require.Equal(t, int64(9), gotB.Root.RootSequence)
	require.Equal(t, int64(9), gotB.Nodes[1].ProjectionSequence)
	require.Equal(t, b.Nodes[2], gotB.Nodes[2])
	// A transition can next touch only B, skipping unrelated engine sequences.
	p.Sequence, p.Roots = 15, p.Roots[1:]
	p.Roots[0].Updates = []db.ProjectBatchNodeParams{batchStoreTestUpdate(b.Nodes[2].NodeID, "starting")}
	require.NoError(t, s.Project(ctx, p))
	gotB, err = s.Read(ctx, "other-owner", b.Root.RootID)
	require.NoError(t, err)
	require.Equal(t, int64(15), gotB.Root.RootSequence)
	require.Equal(t, int64(15), gotB.Nodes[2].ProjectionSequence)
	require.Equal(t, int64(9), gotB.Nodes[1].ProjectionSequence)
	unchangedA, err := s.Read(ctx, "owner", a.Root.RootID)
	require.NoError(t, err)
	require.Equal(t, gotA, unchangedA)
}

func TestBatchCrossRootLateFailureRollback(t *testing.T) {
	for _, failure := range []string{"missing-node", "invalid-state", "foreign-node", "wrong-owner", "wrong-host", "old-incarnation", "stale", "equal", "node-stale", "node-equal"} {
		t.Run(failure, func(t *testing.T) {
			s, ctx, a, b, p := batchStoreTestCrossRoot(t)
			switch failure {
			case "missing-node":
				p.Roots[1].Updates[1].NodeID = "missing"
			case "invalid-state":
				p.Roots[1].Updates[1].State = "unknown"
			case "foreign-node":
				p.Roots[1].Updates[1].NodeID = a.Nodes[1].NodeID
			case "wrong-owner":
				p.Roots[1].Owner = "owner"
			case "wrong-host":
				p.Roots[1].Updates = nil // Isolate the root host fence from node-write guards.
				_, err := s.writer.ExecContext(ctx, "UPDATE batch_nodes SET host_id='other-host' WHERE root_id=?", b.Root.RootID)
				// The same-incarnation FKs disallow changing host piecemeal; update all rows in one statement.
				require.NoError(t, err)
				b, err = s.Read(ctx, "other-owner", b.Root.RootID)
				require.NoError(t, err)
			case "node-stale", "node-equal":
				sequence := int64(9)
				if failure == "node-stale" {
					sequence = 10
				}
				_, err := s.writer.ExecContext(ctx, "UPDATE batch_nodes SET projection_sequence=? WHERE node_id=?", sequence, b.Nodes[1].NodeID)
				require.NoError(t, err)
				b, err = s.Read(ctx, "other-owner", b.Root.RootID)
				require.NoError(t, err)
			case "old-incarnation":
				p.Roots[1].Root = "old-root"
			case "stale":
				p.Sequence = 3
			case "equal":
				p.Sequence = 4
			}
			err := s.Project(ctx, p)
			if failure == "invalid-state" {
				require.ErrorContains(t, err, "CHECK constraint")
			} else {
				require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
			}
			gotA, err := s.Read(ctx, "owner", a.Root.RootID)
			require.NoError(t, err)
			gotB, err := s.Read(ctx, "other-owner", b.Root.RootID)
			require.NoError(t, err)
			require.Equal(t, a, gotA) // includes outbox, root and node sequences
			require.Equal(t, b, gotB)
		})
	}
}

func TestBatchCrossRootDuplicateAndStaleSequence(t *testing.T) {
	s, ctx, a, b, p := batchStoreTestCrossRoot(t)
	require.NoError(t, s.Project(ctx, p))
	beforeA, err := s.Read(ctx, "owner", a.Root.RootID)
	require.NoError(t, err)
	beforeB, err := s.Read(ctx, "other-owner", b.Root.RootID)
	require.NoError(t, err)
	// Root-only projections isolate the sequence fence from node and notice guards.
	for i := range p.Roots {
		p.Roots[i].Updates, p.Roots[i].Notices = nil, nil
	}
	for _, sequence := range []int64{9, 8} {
		p.Sequence = sequence
		require.ErrorIs(t, s.Project(ctx, p), session.ErrBatchProjectionConflict)
		gotA, err := s.Read(ctx, "owner", a.Root.RootID)
		require.NoError(t, err)
		gotB, err := s.Read(ctx, "other-owner", b.Root.RootID)
		require.NoError(t, err)
		require.Equal(t, beforeA, gotA)
		require.Equal(t, beforeB, gotB)
	}
}

func TestBatchControlsHostIncarnationAndCascades(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	snap := batchStoreTestReserve(t, s, ctx)
	_, e := s.CreateControl(ctx, "owner", "wrong", snap.Root.RootID, snap.Nodes[1].NodeID)
	require.Error(t, e)
	c, e := s.CreateControl(ctx, "owner", "host", snap.Root.RootID, snap.Nodes[1].NodeID)
	require.NoError(t, e)
	controls, e := s.PendingControls(ctx, "owner", "wrong", snap.Root.RootID)
	require.NoError(t, e)
	require.Empty(t, controls)
	controls, e = s.PendingControls(ctx, "owner", "host", snap.Root.RootID)
	require.NoError(t, e)
	require.Len(t, controls, 1)
	a := db.AnswerBatchControlRequestParams{RequestID: c.RequestID, RootID: c.RootID, NodeID: c.NodeID, OwnerSessionID: c.OwnerSessionID, HostID: "wrong", AnswerCode: "accepted", AnswerSequence: sql.NullInt64{Int64: 2, Valid: true}, AnsweredAt: sql.NullInt64{Int64: time.Now().Unix(), Valid: true}}
	require.ErrorIs(t, s.AnswerControl(ctx, a), session.ErrBatchProjectionConflict)
	a.HostID = "host"
	a.RootID = "old"
	require.ErrorIs(t, s.AnswerControl(ctx, a), session.ErrBatchProjectionConflict)
	a.RootID = c.RootID
	require.NoError(t, s.AnswerControl(ctx, a))
	require.ErrorIs(t, s.AnswerControl(ctx, a), session.ErrBatchProjectionConflict)
	require.ErrorIs(t, s.DeleteRoot(ctx, "owner", "wrong", c.RootID), session.ErrBatchProjectionConflict)
	require.NoError(t, s.DeleteRoot(ctx, "owner", "host", c.RootID))
	var count int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM batch_control_requests").Scan(&count))
	require.Zero(t, count)
	snap = batchStoreTestReserve(t, s, ctx)
	_, e = s.CreateControl(ctx, "owner", "host", snap.Root.RootID, snap.Nodes[1].NodeID)
	require.NoError(t, e)
	_, e = conn.ExecContext(ctx, "DELETE FROM sessions WHERE id='owner'")
	require.NoError(t, e)
	for _, table := range []string{"batch_nodes", "batch_control_requests"} {
		require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count))
		require.Zero(t, count)
	}
}

func batchStoreTestDB(t *testing.T) (*BatchStore, *sql.DB, context.Context) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Connect(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(conn)) })
	require.NoError(t, seedSession(ctx, db.New(conn), "owner"))
	return NewBatchStore(conn), conn, ctx
}
func batchStoreTestString(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
func batchStoreTestTask() BatchReservationNode {
	return BatchReservationNode{Values: db.ReserveBatchNodeParams{Kind: "task", TaskKind: batchStoreTestString("test"), State: "pending", ControlState: "none"}}
}

func batchStoreTestReservation() BatchReservation {
	return BatchReservation{Owner: "owner", Host: "host", ToolCallID: "call", InputHash: "hash", Sequence: 1, Root: BatchReservationNode{Values: db.ReserveBatchNodeParams{Kind: "batch", Mode: batchStoreTestString("parallel"), State: "pending", ControlState: "none"}, Children: []BatchReservationNode{batchStoreTestTask(), batchStoreTestTask()}}}
}

func batchStoreTestReserve(t *testing.T, s *BatchStore, ctx context.Context) BatchSnapshot {
	t.Helper()
	r, err := s.Reserve(ctx, batchStoreTestReservation())
	require.NoError(t, err)
	return r.Snapshot
}

func batchStoreTestUpdate(id, state string) db.ProjectBatchNodeParams {
	return db.ProjectBatchNodeParams{NodeID: id, State: state, ControlState: "none"}
}

func batchStoreTestNotice(id string) db.SelectBatchNodeNoticeParams {
	return db.SelectBatchNodeNoticeParams{NodeID: id, NoticeKind: batchStoreTestString("task"), NoticeState: batchStoreTestString("completed"), NoticeCause: batchStoreTestString(""), NoticeOrdinal: sql.NullInt64{Int64: 0, Valid: true}, NoticeCompleted: 1, Wake: 1}
}

// PLAN-TX (P1c) persistence tests. The engine-side payload construction is
// covered by jobbatch's own tests; these exercise the store contract: the
// detached logic rows are written in the SAME transaction as the tree,
// everything or nothing survives a failed commit, and the read-back returns
// nodes + definitions + decisions + delta from one consistent snapshot.

func batchStoreTestLogicDefinition(node, name, needs, ifSrc string) db.BatchLogicDefinitionRow {
	row := db.BatchLogicDefinitionRow{NodeID: node, Name: name, NeedsJSON: needs, DefinitionVersion: 1}
	if ifSrc != "" {
		row.IfSource = &ifSrc
	}
	return row
}

// D1 (reserve): Submit persists per-leaf definitions in the reservation
// transaction and the read-back returns the complete image; a late failure
// after the tree insert rolls the logic rows back with everything else; a
// legacy no-logic reservation writes NOTHING and reads back an empty image.
func TestBatchStoreLogicReserveReadBackAndAtomicity(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	p := batchStoreTestReservation()
	p.RootID, p.ToolCallID, p.InputHash = "r1", "call-logic", "hash-logic"
	p.Definitions = []db.BatchLogicDefinitionRow{
		batchStoreTestLogicDefinition("r1.1", "a", "[]", ""),
		batchStoreTestLogicDefinition("r1.2", "b", `["a"]`, "needs.a.result == 'completed'"),
	}
	res, err := s.ReserveIdentity(ctx, p)
	require.NoError(t, err)
	require.Len(t, res.Snapshot.Logic.Definitions, 2, "definitions read back in the reservation snapshot")
	require.Empty(t, res.Snapshot.Logic.Decisions)
	require.Empty(t, res.Snapshot.Logic.Delta)
	require.Equal(t, "b", res.Snapshot.Logic.Definitions[1].Name)
	require.NotNil(t, res.Snapshot.Logic.Definitions[1].IfSource)

	// Failure AFTER the tree insert and a definition INSERT (foreign node
	// target): the transaction aborts and the already-inserted tree and
	// definition rows roll back together.
	late := p
	late.RootID, late.ToolCallID, late.Sequence = "r2", "call-late", 2
	late.Definitions = []db.BatchLogicDefinitionRow{batchStoreTestLogicDefinition("r2.missing", "a", "[]", "")}
	_, err = s.ReserveIdentity(ctx, late)
	require.Error(t, err)
	var count int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT count(*) FROM batch_nodes WHERE root_id = 'r2'`).Scan(&count))
	require.Zero(t, count, "failed reservation left no tree rows")
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT count(*) FROM batch_logic_definitions WHERE root_id = 'r2'`).Scan(&count))
	require.Zero(t, count, "failed reservation left no logic rows")

	// Legacy no-logic reservation: NO rows for this root in ANY of the three
	// logic tables, no delta rows anywhere, and an empty read-back image.
	legacy := batchStoreTestReservation()
	legacy.RootID, legacy.ToolCallID, legacy.InputHash = "r3", "call-legacy", "hash-legacy"
	lres, err := s.ReserveIdentity(ctx, legacy)
	require.NoError(t, err)
	require.Empty(t, lres.Snapshot.Logic.Definitions)
	require.Empty(t, lres.Snapshot.Logic.Decisions)
	require.Empty(t, lres.Snapshot.Logic.Delta)
	for _, table := range []string{"batch_logic_definitions", "batch_logic_decisions", "batch_logic_add_delta"} {
		require.NoError(t, conn.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE root_id = 'r3'`).Scan(&count), table)
		require.Zero(t, count, "legacy batch wrote rows into "+table)
	}
	require.NoError(t, conn.QueryRowContext(ctx,
		`SELECT count(*) FROM batch_logic_add_delta`).Scan(&count))
	require.Zero(t, count, "no delta rows exist anywhere after a legacy-only store")
}

// Identical logic Submit retry attaches ONCE: the stored logic image is
// reused (no duplicate PK insert), a different logic payload on the same
// spec hash is refused, and a legacy attach stays legacy.
func TestBatchStoreLogicAttachReusesImage(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	p := batchStoreTestReservation()
	p.RootID, p.ToolCallID, p.InputHash, p.Sequence = "r1", "call-attach", "hash-attach", 1
	p.Definitions = []db.BatchLogicDefinitionRow{
		batchStoreTestLogicDefinition("r1.1", "a", "[]", ""),
		batchStoreTestLogicDefinition("r1.2", "b", `["a"]`, "failure()"),
	}
	first, err := s.ReserveIdentity(ctx, p)
	require.NoError(t, err)
	require.Len(t, first.Snapshot.Logic.Definitions, 2)
	retry, err := s.ReserveIdentity(ctx, p)
	require.NoError(t, err)
	require.True(t, retry.Attached)
	require.Len(t, retry.Snapshot.Logic.Definitions, 2)
	require.Equal(t, int64(2), commitHookCount(t, conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='r1'`))
	diverge := p
	diverge.Definitions = []db.BatchLogicDefinitionRow{batchStoreTestLogicDefinition("r1.1", "a", "[]", "")}
	_, err = s.ReserveIdentity(ctx, diverge)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	// Definition version is part of the comparison.
	version := p
	version.Definitions = append([]db.BatchLogicDefinitionRow(nil), p.Definitions...)
	version.Definitions[0].DefinitionVersion = 2
	_, err = s.ReserveIdentity(ctx, version)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	// logic → legacy replay: a legacy-shaped payload (no definitions) on the
	// live logic root is refused — the private payload is not in the hash.
	shadow := p
	shadow.Definitions = nil
	_, err = s.ReserveIdentity(ctx, shadow)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	// legacy → logic replay: definitions on the live legacy root, hashing
	// identically, are refused too.
	legacy := batchStoreTestReservation()
	legacy.RootID, legacy.ToolCallID, legacy.InputHash, legacy.Sequence = "r2", "call-legacy-attach", "hash-legacy", 2
	_, err = s.ReserveIdentity(ctx, legacy)
	require.NoError(t, err)
	logicOnLegacy := legacy
	logicOnLegacy.Definitions = []db.BatchLogicDefinitionRow{batchStoreTestLogicDefinition("r2.1", "a", "[]", "")}
	_, err = s.ReserveIdentity(ctx, logicOnLegacy)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	reLegacy, err := s.ReserveIdentity(ctx, legacy)
	require.NoError(t, err)
	require.True(t, reLegacy.Attached)
	require.Empty(t, reLegacy.Snapshot.Logic.Definitions)
}

// Failure at a POST-COMMIT read: a cancelled context fails the snapshot read
// instead of fabricating data; the already committed store state is
// untouched. (The in-transaction read-back cut is a separate test above.)
func TestBatchStoreLogicReadFailureIsHonest(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	p := batchStoreTestReservation()
	p.RootID, p.ToolCallID, p.InputHash = "r1", "call-read", "hash-read"
	p.Definitions = []db.BatchLogicDefinitionRow{batchStoreTestLogicDefinition("r1.1", "a", "[]", "")}
	_, err := s.ReserveIdentity(ctx, p)
	require.NoError(t, err)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.Read(cancelled, "owner", "r1")
	require.Error(t, err, "failed read must surface, never become an empty image")
	require.Equal(t, int64(1), commitHookCount(t, conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='r1'`))
	snap, err := s.Read(ctx, "owner", "r1")
	require.NoError(t, err)
	require.Len(t, snap.Logic.Definitions, 1)
}

// Item 2 negative gate: a wholly legacy Add onto a legacy root carries the
// exact created list but Delta stays false — NO logic rows anywhere, while
// the addition itself commits.
func TestBatchStoreLogicLegacyAddWritesNothing(t *testing.T) {
	env := newCommitHookEnv(t)
	legacy := batchStoreTestReservation()
	legacy.Host, legacy.RunnerID = env.id.Host, env.id.Runner // one identity for reserve+project
	legacy.RootID, legacy.ToolCallID, legacy.InputHash = "rL", "call-legacy-add", "hash-legacy-add"
	_, err := env.store.ReserveIdentity(env.ctx, legacy)
	require.NoError(t, err)
	created := jobbatch.NodeView{
		ID: "rL.3", Root: "rL", Parent: "rL", Ordinal: 3,
		Kind: jobbatch.KindTask, State: jobbatch.StateStarting, Control: jobbatch.ControlNone,
	}
	tr := jobbatch.Transition{
		Sequence: 2, Event: jobbatch.Event{
			Type: jobbatch.EventAdd, Parent: "rL", Items: []jobbatch.Spec{commitHookTask()},
		}, Changed: []jobbatch.NodeView{created},
		Logic: jobbatch.LogicProjection{
			Created:  []jobbatch.LogicCreatedNode{{Root: "rL", Node: "rL.3", Parent: "rL", Ordinal: 3}},
			AddRoots: []jobbatch.LogicCreatedNode{{Root: "rL", Node: "rL.3", Parent: "rL", Ordinal: 3}},
		},
	}
	require.NoError(t, batchCommitProject(env.ctx, env.store, env.id, false, tr))
	require.Equal(t, int64(4), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='rL'`))
	for _, table := range []string{"batch_logic_definitions", "batch_logic_decisions", "batch_logic_add_delta"} {
		require.Zero(t, commitHookCount(t, env.conn, `SELECT count(*) FROM `+table), table)
	}
}

// Failure AT in-transaction READ-BACK: injected after every insert and
// before the snapshot read, the whole reservation rolls back — nodes,
// definitions, checkpoint: nothing survives; the clean retry lands fully.
func TestBatchStoreLogicReadBackFaultRollsBack(t *testing.T) {
	s, conn, ctx := batchStoreTestDB(t)
	p := batchStoreTestReservation()
	p.RootID, p.ToolCallID, p.InputHash = "r1", "call-readback", "hash-readback"
	p.Definitions = []db.BatchLogicDefinitionRow{batchStoreTestLogicDefinition("r1.1", "a", "[]", "")}
	s.snapshotFault = func() error { return errors.New("read-back fault") }
	_, err := s.ReserveIdentity(ctx, p)
	require.ErrorContains(t, err, "read-back fault")
	require.Zero(t, commitHookCount(t, conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r1'`))
	require.Zero(t, commitHookCount(t, conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='r1'`))
	require.Zero(t, commitHookCount(t, conn, `SELECT count(*) FROM batch_runner_checkpoints`))
	s.snapshotFault = nil
	res, err := s.ReserveIdentity(ctx, p)
	require.NoError(t, err)
	require.Len(t, res.Snapshot.Logic.Definitions, 1)
}

// D2/D3 (project): exact delta for every created node (nested included,
// parent-local ordinals) gated by the Delta bit; additions driven by
// AddRoots alone; the skip decision lands WITH its node Changed update
// (real skip persistence against the base outcome_state CHECK); failures at
// the four commit cuts — before the first write, mid-commit, at commit and
// read-back — roll back cleanly, and a clean retry carrying views for the
// ACTUAL retry IDs lands completely. Reserve and project run under the SAME
// host/runner identity (env.id), the projection fences require it.
func TestBatchCommitLogicProjectAddDeltaAndRollback(t *testing.T) {
	env := newCommitHookEnv(t)
	p := batchStoreTestReservation()
	p.Host, p.RunnerID = env.id.Host, env.id.Runner
	p.RootID, p.ToolCallID, p.InputHash = "r1", "call-delta", "hash-delta"
	_, err := env.store.ReserveIdentity(env.ctx, p)
	require.NoError(t, err)
	starting := jobbatch.NodeView{
		ID: "r1.1", Root: "r1", Parent: "r1", Ordinal: 1, Kind: jobbatch.KindTask,
		State: jobbatch.StateStarting, Control: jobbatch.ControlNone,
	}
	// The skip decision's own node Changed update: the decided leaf lands
	// terminal with its typed skip outcome (outcome_state stays '' — the
	// base CHECK reserves it for executor outcomes).
	skipped := starting
	skipped.ID, skipped.Ordinal = "r1.2", 2
	skipped.State = jobbatch.StateSkipped
	skipped.Outcome = jobbatch.Outcome{State: jobbatch.StateSkipped, Code: "condition_false"}
	createdRoot := starting
	createdRoot.ID, createdRoot.Ordinal, createdRoot.Kind = "r1.3", 3, jobbatch.KindBatch
	createdRoot.Mode = jobbatch.ModeParallel
	createdLeaf := starting
	createdLeaf.ID, createdLeaf.Parent, createdLeaf.Ordinal = "r1.3.1", "r1.3", 1
	tr := jobbatch.Transition{
		Sequence: 2, Event: jobbatch.Event{
			Type: jobbatch.EventAdd, Parent: "r1",
			Items: []jobbatch.Spec{commitHookBatch(jobbatch.NotifyAll, commitHookTask())},
		}, Changed: []jobbatch.NodeView{starting, skipped, createdRoot, createdLeaf},
		Logic: jobbatch.LogicProjection{
			Created: []jobbatch.LogicCreatedNode{
				{Root: "r1", Node: "r1.3", Parent: "r1", Ordinal: 3},
				{Root: "r1", Node: "r1.3.1", Parent: "r1.3", Ordinal: 1},
			},
			AddRoots:    []jobbatch.LogicCreatedNode{{Root: "r1", Node: "r1.3", Parent: "r1", Ordinal: 3}},
			Delta:       true,
			Definitions: []jobbatch.LogicDefinitionRecord{{Root: "r1", Node: "r1.3.1", Name: "c"}},
			Decisions:   []jobbatch.LogicDecisionRecord{{Root: "r1", Node: "r1.2", State: jobbatch.StateSkipped, Reason: "condition_false"}},
		},
	}
	require.NoError(t, batchCommitProject(env.ctx, env.store, env.id, false, tr))
	require.Equal(t, int64(2), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r1' AND node_id IN ('r1.3','r1.3.1')`),
		"nested subtree inserted at the explicit direct-root ordinal")
	require.Equal(t, int64(2), commitHookCount(t, env.conn,
		`SELECT count(*) FROM batch_logic_add_delta WHERE root_id='r1' AND sequence=2`))
	require.Equal(t, int64(1), commitHookCount(t, env.conn,
		`SELECT count(*) FROM batch_logic_definitions WHERE root_id='r1' AND node_id='r1.3.1'`))
	require.Equal(t, int64(1), commitHookCount(t, env.conn,
		`SELECT count(*) FROM batch_logic_decisions WHERE root_id='r1' AND node_id='r1.2' AND outcome_state='skipped' AND reason='condition_false' AND decision_sequence=2`))
	// The skipped node row itself: state skipped, no executor outcome.
	row := commitHookReadNode(t, env.conn, "r1.2")
	require.Equal(t, "skipped", row.State)
	require.Equal(t, "", row.OutcomeState, "outcome_state carries no synthetic skip")
	require.Equal(t, "condition_false", row.OutcomeCode)
	// One consistent read: nodes + definitions + decisions + delta together.
	snap, err := env.store.Read(env.ctx, env.id.Owner, "r1")
	require.NoError(t, err)
	require.Len(t, snap.Nodes, 5)
	require.Len(t, snap.Logic.Definitions, 1)
	require.Len(t, snap.Logic.Decisions, 1)
	require.Len(t, snap.Logic.Delta, 2)

	// Legacy leaf into the logic-bearing root: Delta latches from the branch.
	legacyRoot := createdRoot
	legacyRoot.ID, legacyRoot.Ordinal, legacyRoot.Kind = "r1.5", 5, jobbatch.KindTask
	legacyRoot.Mode = ""
	legacy := tr
	legacy.Sequence = 3
	legacy.Event.Items = []jobbatch.Spec{commitHookTask()}
	legacy.Changed = []jobbatch.NodeView{legacyRoot}
	legacy.Logic = jobbatch.LogicProjection{
		Created:  []jobbatch.LogicCreatedNode{{Root: "r1", Node: "r1.5", Parent: "r1", Ordinal: 5}},
		AddRoots: []jobbatch.LogicCreatedNode{{Root: "r1", Node: "r1.5", Parent: "r1", Ordinal: 5}},
		Delta:    true,
	}
	require.NoError(t, batchCommitProject(env.ctx, env.store, env.id, false, legacy))
	require.Equal(t, int64(6), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r1'`))
	require.Equal(t, int64(3), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_add_delta WHERE root_id='r1'`),
		"legacy leaf into logic root still persists its exact delta")
	require.Equal(t, int64(1), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='r1'`))
	require.Equal(t, int64(1), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_decisions WHERE root_id='r1'`))

	// Cut 1, before the first write: a stale sequence fails the advance
	// fence before any statement touches a row (views now name their own IDs).
	foreignRoot := tr
	foreignRoot.Sequence = 3
	foreignRoot.Changed = []jobbatch.NodeView{createdRoot, createdLeaf}
	require.Error(t, batchCommitProject(env.ctx, env.store, env.id, false, foreignRoot))
	require.Equal(t, int64(6), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes`))
	require.Equal(t, int64(3), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_add_delta`))

	// Cut 2, mid-commit: a foreign decision fails AFTER the definition
	// insert; the whole projection rolls back.
	failed := tr
	failed.Sequence = 5
	failed.Changed = []jobbatch.NodeView{createdRoot, createdLeaf}
	failed.Logic.Created = []jobbatch.LogicCreatedNode{
		{Root: "r1", Node: "r1.6", Parent: "r1", Ordinal: 6},
		{Root: "r1", Node: "r1.6.1", Parent: "r1.6", Ordinal: 1},
	}
	failed.Logic.AddRoots = []jobbatch.LogicCreatedNode{{Root: "r1", Node: "r1.6", Parent: "r1", Ordinal: 6}}
	failed.Logic.Definitions = []jobbatch.LogicDefinitionRecord{{Root: "r1", Node: "r1.6.1", Name: "d"}}
	failed.Logic.Decisions = []jobbatch.LogicDecisionRecord{{Root: "r1", Node: "r1.99", State: jobbatch.StateSkipped, Reason: "condition_false"}}
	require.Error(t, batchCommitProject(env.ctx, env.store, env.id, false, failed))
	require.Equal(t, int64(6), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r1'`))
	require.Equal(t, int64(3), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_add_delta WHERE root_id='r1'`))
	require.Equal(t, int64(3), commitHookReadNode(t, env.conn, "r1").RootSequence)
	// Clean retry: the same Add without the bad decision, carrying views for
	// the ACTUAL retry IDs (r1.6 / r1.6.1), commits fully.
	retry := failed
	retry.Logic.Decisions = nil
	retryViewRoot, retryViewLeaf := createdRoot, createdLeaf
	retryViewRoot.ID, retryViewRoot.Ordinal = "r1.6", 6
	retryViewLeaf.ID, retryViewLeaf.Parent, retryViewLeaf.Ordinal = "r1.6.1", "r1.6", 1
	retry.Changed = []jobbatch.NodeView{retryViewRoot, retryViewLeaf}
	require.NoError(t, batchCommitProject(env.ctx, env.store, env.id, false, retry))
	require.Equal(t, int64(5), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_add_delta WHERE root_id='r1'`))
	require.Equal(t, int64(8), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r1'`))
	require.Equal(t, "starting", commitHookReadNode(t, env.conn, "r1.6.1").State,
		"retry views project the created subtree's initial states")

	// Cut 3, at commit: a commit-boundary hook aborts the whole tx.
	env.store.busyRetry.beforeCommit = func(*sql.Tx) error { return errors.New("commit fault") }
	atCommit := p
	atCommit.RootID, atCommit.ToolCallID, atCommit.Sequence, atCommit.InputHash = "r9", "call-commit", 9, "hash-commit"
	atCommit.Definitions = []db.BatchLogicDefinitionRow{batchStoreTestLogicDefinition("r9.1", "a", "[]", "")}
	_, err = env.store.ReserveIdentity(env.ctx, atCommit)
	require.ErrorContains(t, err, "commit fault")
	require.Zero(t, commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r9'`))
	env.store.busyRetry.beforeCommit = nil
	recovered, err := env.store.ReserveIdentity(env.ctx, atCommit)
	require.NoError(t, err)
	require.Len(t, recovered.Snapshot.Logic.Definitions, 1, "retry after commit fault lands completely")

	// Cut 4, read-back: injected after every write and before the commit
	// boundary, the whole projection rolls back; the clean retry lands.
	env.store.snapshotFault = func() error { return errors.New("project read-back fault") }
	atRead := p
	atRead.RootID, atRead.ToolCallID, atRead.Sequence, atRead.InputHash = "r8", "call-readback", 8, "hash-readback"
	atRead.Definitions = []db.BatchLogicDefinitionRow{batchStoreTestLogicDefinition("r8.1", "a", "[]", "")}
	_, err = env.store.ReserveIdentity(env.ctx, atRead)
	require.ErrorContains(t, err, "project read-back fault")
	require.Zero(t, commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r8'`))
	require.Zero(t, commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='r8'`))
	env.store.snapshotFault = nil
	reRead, err := env.store.ReserveIdentity(env.ctx, atRead)
	require.NoError(t, err)
	require.Len(t, reRead.Snapshot.Logic.Definitions, 1)
}

// Real engine-to-store round trip for an actual `if:false` decision: a live
// Runner with the commit-hook adapter persists the closed skip — the node
// row lands state='skipped' with NO executor outcome and the decision row
// carries the typed reason and the committing sequence.
func TestBatchCommitLogicSkipEngineRoundTrip(t *testing.T) {
	env := newCommitHookEnv(t)
	producer, err := jobbatch.LogicLeaf("g", "")
	require.NoError(t, err)
	consumer, err := jobbatch.LogicLeaf("cd", "false", "g")
	require.NoError(t, err)
	spec := jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Items: []jobbatch.Spec{producer, consumer}}}
	r, e, ctx := commitHookRunner(t, env.adapter())
	commitHookSubmit(t, ctx, r, "rt", spec, "call-skip")
	require.Equal(t, int64(2), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='rt'`))
	a := commitHookAccept(t, ctx, r, e, nil)
	require.Equal(t, jobbatch.ID("rt.1"), a.launch.ID, "only the decided producer starts")
	commitHookFinish(t, ctx, r, a, jobbatch.Result{State: jobbatch.StateCompleted})
	row := commitHookReadNode(t, env.conn, "rt.2")
	require.Equal(t, "skipped", row.State)
	require.Equal(t, "", row.OutcomeState, "outcome_state stays executor-only; the skip lives in state + decision row")
	require.Equal(t, "condition_false", row.OutcomeCode)
	require.Equal(t, int64(1), commitHookCount(t, env.conn,
		`SELECT count(*) FROM batch_logic_decisions WHERE root_id='rt' AND node_id='rt.2' AND outcome_state='skipped' AND reason='condition_false'`))
	require.Zero(t, commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_add_delta`))
}

// Submit-boundary subcase: an immediately false, no-needs logic leaf skips
// IN the Submit transition itself, so the RESERVATION insert (not just the
// later projection) must route the outcome through batchCommitOutcomeState —
// the base CHECK excludes 'skipped' from outcome_state.
func TestBatchCommitLogicSkipOnSubmitReservation(t *testing.T) {
	env := newCommitHookEnv(t)
	bad, err := jobbatch.LogicLeaf("bad", "false")
	require.NoError(t, err)
	spec := jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Items: []jobbatch.Spec{bad}}}
	r, _, ctx := commitHookRunner(t, env.adapter())
	b := commitHookSubmit(t, ctx, r, "ri", spec, "call-skip-submit")
	commitHookWait(t, ctx, b) // the one-leaf root settles inside its own submit event
	row := commitHookReadNode(t, env.conn, "ri.1")
	require.Equal(t, "skipped", row.State)
	require.Equal(t, "", row.OutcomeState, "reservation insert carries no synthetic skip in outcome_state")
	require.Equal(t, "condition_false", row.OutcomeCode)
	require.Equal(t, int64(1), commitHookCount(t, env.conn,
		`SELECT count(*) FROM batch_logic_decisions WHERE root_id='ri' AND node_id='ri.1' AND outcome_state='skipped' AND reason='condition_false'`))
}

// Identical Submit replay after a later logic Add must attach: the replay is
// compared against the definitions the ORIGINAL Submit created (nodes
// recorded in the durable Add delta are excluded), not the whole expanded
// durable image. The replay still detects divergence: a changed Submit
// definition, a smuggled Add definition or a legacy-shaped payload all fail
// with ErrBatchInputMismatch.
func TestBatchStoreLogicSubmitReplayAfterAddAttaches(t *testing.T) {
	env := newCommitHookEnv(t)
	p := batchStoreTestReservation()
	p.Host, p.RunnerID = env.id.Host, env.id.Runner
	p.RootID, p.ToolCallID, p.InputHash = "r1", "call-replay", "hash-replay"
	p.Definitions = []db.BatchLogicDefinitionRow{
		batchStoreTestLogicDefinition("r1.1", "a", "[]", ""),
		batchStoreTestLogicDefinition("r1.2", "b", `["a"]`, "needs.a.result == 'completed'"),
	}
	// The Submit carries its own checkpoint (one identity, env.id, for
	// reserve and project), as batchCommit's reservation path does.
	p.Checkpoint = &db.UpdateBatchRunnerCheckpointParams{
		HostID: env.id.Host, RunnerID: env.id.Runner, Sequence: 1,
		EventType: "submit", Final: 0, UpdatedAt: 1,
	}
	_, err := env.store.ReserveIdentity(env.ctx, p)
	require.NoError(t, err)
	// A logic Add extends the root: node r1.3 with definition "c", delta
	// recorded durably (identity env.id, the projection fences require it).
	add := jobbatch.Transition{
		Sequence: 2, Event: jobbatch.Event{
			Type: jobbatch.EventAdd, Parent: "r1", Items: []jobbatch.Spec{commitHookTask()},
		}, Changed: []jobbatch.NodeView{{
			ID: "r1.3", Root: "r1", Parent: "r1", Ordinal: 3, Kind: jobbatch.KindTask,
			State: jobbatch.StateStarting, Control: jobbatch.ControlNone,
		}},
		Logic: jobbatch.LogicProjection{
			Created:     []jobbatch.LogicCreatedNode{{Root: "r1", Node: "r1.3", Parent: "r1", Ordinal: 3}},
			AddRoots:    []jobbatch.LogicCreatedNode{{Root: "r1", Node: "r1.3", Parent: "r1", Ordinal: 3}},
			Delta:       true,
			Definitions: []jobbatch.LogicDefinitionRecord{{Root: "r1", Node: "r1.3", Name: "c"}},
		},
	}
	require.NoError(t, batchCommitProject(env.ctx, env.store, env.id, false, add))
	require.Equal(t, int64(3), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='r1'`))
	// The identical Submit replay now attaches (pre-fix it faced the whole
	// expanded image and was refused with ErrBatchInputMismatch). The replay
	// drops the stale checkpoint (a live attach must not rewrite it).
	attach := p
	attach.Checkpoint = nil
	replay, err := env.store.ReserveIdentity(env.ctx, attach)
	require.NoError(t, err)
	require.True(t, replay.Attached)
	require.Len(t, replay.Snapshot.Logic.Definitions, 3, "the stored image stays the expanded set")
	require.Equal(t, int64(3), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='r1'`), "replay inserts nothing")
	// KNOWN DEFECT (OPEN): a checkpoint-bearing Submit replay still carries
	// its original sequence-1 checkpoint; the Add advanced the stored
	// checkpoint to sequence 2, and UpdateBatchRunnerCheckpoint's SQL (owned
	// elsewhere, not edited here) only advances when
	// excluded.sequence > existing.sequence, so the stale-sequence update
	// touches 0 rows and ReserveIdentity surfaces
	// session.ErrBatchProjectionConflict from BatchRequireRow instead of
	// attaching. Pinned here as the current contract until the checkpoint
	// handling is fixed.
	stale := p
	_, err = env.store.ReserveIdentity(env.ctx, stale)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	// Divergence detection survives: a changed original definition fails.
	diverge := p
	diverge.Definitions = []db.BatchLogicDefinitionRow{
		batchStoreTestLogicDefinition("r1.1", "a", "[]", "failure()"),
		batchStoreTestLogicDefinition("r1.2", "b", `["a"]`, "needs.a.result == 'completed'"),
	}
	_, err = env.store.ReserveIdentity(env.ctx, diverge)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	// Smuggling the Add leaf's definition into the Submit replay fails too:
	// the replay set is the Submit's own, not the whole durable image.
	smuggled := p
	smuggled.Definitions = append(smuggled.Definitions, batchStoreTestLogicDefinition("r1.3", "c", "[]", ""))
	_, err = env.store.ReserveIdentity(env.ctx, smuggled)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	// Legacy-shaped replay on the live logic root is still refused.
	shadow := p
	shadow.Definitions = nil
	_, err = env.store.ReserveIdentity(env.ctx, shadow)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
}
