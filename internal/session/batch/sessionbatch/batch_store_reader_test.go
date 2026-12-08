package sessionbatch

// PD11B change (a): read-pool routing of pure batch reads. Read must run its
// read-only tx on the optional reader pool, never on the single-connection
// writer; nil/identical readers keep the pre-PD11B writer-routed behavior,
// and a WAL reader observes committed writes (read-your-committed-write).

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// batchReaderTestDBs opens a writer pool and a WAL read pool on the same
// fresh database and releases BOTH via t.Cleanup (db.ReleaseConn).
func batchReaderTestDBs(t *testing.T) (ctx context.Context, w, r *sql.DB) {
	t.Helper()
	ctx = t.Context()
	dataDir := t.TempDir()
	var err error
	w, err = db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(w)) })
	r, err = db.ConnectRead(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(r)) })
	// batch_nodes.owner_session_id references sessions(id); seed the owner
	// through the writer like the other BatchStore fixtures.
	require.NoError(t, seedSession(ctx, db.New(w), "owner"))
	return ctx, w, r
}

func TestBatchStoreReadThroughReader(t *testing.T) {
	ctx, w, r := batchReaderTestDBs(t)
	if r == w {
		t.Skip("degraded mode: read pool is the writer")
	}
	storeW := NewBatchStore(w)
	storeR := NewBatchStoreWithReader(w, r)
	snap := batchStoreTestReserve(t, storeW, ctx)
	root := snap.Root.RootID

	// Hold the writer's ONLY connection with an open tx (trivial query
	// first so the connection is really checked out). If Read regressed to
	// the writer pool, its BeginTx would block behind this tx and the 10s
	// timeout below would fire.
	holdTx, err := w.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holdTx.Rollback() }()
	var one int
	require.NoError(t, holdTx.QueryRowContext(ctx, "SELECT 1").Scan(&one))

	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	type readResult struct {
		snap BatchSnapshot
		err  error
	}
	ch := make(chan readResult, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s, e := storeR.Read(readCtx, "owner", root)
		ch <- readResult{snap: s, err: e}
	}()
	// Join the reader goroutine on every exit path (the deferred cancel and
	// rollback above run first, which unblocks it on the failure branch).
	t.Cleanup(func() { <-done })
	select {
	case res := <-ch:
		require.NoError(t, res.err)
		require.Equal(t, root, res.snap.Root.RootID)
		require.Len(t, res.snap.Nodes, 3)
	case <-readCtx.Done():
		t.Fatalf("storeR.Read blocked: read tx did not run on the reader pool")
	}
}

func TestBatchStoreReaderReadYourCommittedWrite(t *testing.T) {
	ctx, w, r := batchReaderTestDBs(t)
	if r == w {
		t.Skip("degraded mode: read pool is the writer")
	}
	storeW := NewBatchStore(w)
	storeR := NewBatchStoreWithReader(w, r)
	snap := batchStoreTestReserve(t, storeW, ctx)
	root := snap.Root.RootID

	got, err := storeR.Read(ctx, "owner", root)
	require.NoError(t, err)
	require.Equal(t, root, got.Root.RootID)
	require.Len(t, got.Nodes, 3)

	// Terminal projection through the writer (fences host/runner via
	// AdvanceBatchRootSequence — same shape as batch_stop_fence_test.go).
	p := BatchProjection{Host: snap.Root.HostID, RunnerID: snap.Root.RunnerID, Sequence: 2, Roots: []BatchRootProjection{{Owner: "owner", Root: root, Updates: []db.ProjectBatchNodeParams{batchStoreTestUpdate(snap.Root.NodeID, "completed")}}}}
	require.NoError(t, storeW.Project(ctx, p))

	after, err := storeR.Read(ctx, "owner", root)
	require.NoError(t, err)
	require.Equal(t, "completed", after.Root.State)
}

func TestBatchStoreReaderParityWithWriterStore(t *testing.T) {
	ctx, w, r := batchReaderTestDBs(t)
	storeW := NewBatchStore(w)
	snap := batchStoreTestReserve(t, storeW, ctx)
	root := snap.Root.RootID

	viaReader, err := NewBatchStoreWithReader(w, r).Read(ctx, "owner", root)
	require.NoError(t, err)
	require.Equal(t, snap, viaReader)

	// Degraded variants share the writer; only functional parity here (no
	// hold tx — they legitimately need the writer connection).
	viaNil, err := NewBatchStore(w).Read(ctx, "owner", root)
	require.NoError(t, err)
	require.Equal(t, snap, viaNil)
	viaSame, err := NewBatchStoreWithReader(w, w).Read(ctx, "owner", root)
	require.NoError(t, err)
	require.Equal(t, snap, viaSame)
}

// Identical Submit replay after a later logic Add must attach: the replay is
// compared against the definitions the ORIGINAL Submit created (nodes
// recorded in the durable Add delta are excluded), not the whole expanded
// durable image. The checkpoint write is still ATTEMPTED on every replay; a
// zero-row result is a recorded no-op only for an exact-identity live attach
// whose stored checkpoint sequence is >= the attempted one (read in the same
// tx). A higher-than-stored attached replay attempts SQL and stays
// ErrBatchProjectionConflict, and divergence still detects: a changed Submit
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
	// expanded image and was refused with ErrBatchInputMismatch). Checkpoint
	// nil: nothing is attempted, the replay attaches.
	attach := p
	attach.Checkpoint = nil
	replay, err := env.store.ReserveIdentity(env.ctx, attach)
	require.NoError(t, err)
	require.True(t, replay.Attached)
	require.Len(t, replay.Snapshot.Logic.Definitions, 3, "the stored image stays the expanded set")
	require.Equal(t, int64(3), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_logic_definitions WHERE root_id='r1'`), "replay inserts nothing")
	// Replay contract: the checkpoint write is attempted even on attach. The
	// STALE sequence-1 replay touches 0 rows (1 < stored 2); because the
	// attach is the exact same reservation (owner/host/runner/root/tool_call/
	// input_hash) and the stored sequence >= attempted, the zero-row write is
	// a recorded no-op and the replay attaches with the stored checkpoint
	// untouched at the Add's sequence 2.
	stale := p
	replayed, err := env.store.ReserveIdentity(env.ctx, stale)
	require.NoError(t, err)
	require.True(t, replayed.Attached)
	seq, eventType, final := commitHookCheckpoint(t, env.conn, env.id.Runner)
	require.Equal(t, int64(2), seq, "stored checkpoint did not decrease under the stale replay")
	require.Equal(t, "add", eventType, "stored checkpoint stays the Add's row")
	require.Equal(t, int64(0), final)
	// HIGHER-than-stored attached replay: sequence 3 > stored 2, so the SQL
	// MUST be attempted. Force it to change zero rows with a BEFORE UPDATE
	// trigger raising IGNORE; the no-op fence refuses (stored < attempted)
	// and the replay fails with ErrBatchProjectionConflict, storing nothing.
	// Revert-check scope (per-case, round 2): this case is the FIRST failing
	// assertion for the mutation "after zero rows, accept regardless of
	// stored sequence" (drop `stored < p.Checkpoint.Sequence`): the mutatee
	// would attach here, and require.ErrorIs below fails first. It does NOT
	// catch a "skip the checkpoint SQL unless attached" mutation — this
	// replay is attached on both sides of that mutation, so the mutation
	// changes nothing observable here.
	higher := p
	higher.Checkpoint = &db.UpdateBatchRunnerCheckpointParams{
		HostID: env.id.Host, RunnerID: env.id.Runner, Sequence: 3,
		EventType: "submit", Final: 1, UpdatedAt: 2,
	}
	_, err = env.conn.ExecContext(env.ctx,
		`CREATE TRIGGER batch_replay_force_zero BEFORE UPDATE ON batch_runner_checkpoints BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	_, err = env.store.ReserveIdentity(env.ctx, higher)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	_, err = env.conn.ExecContext(env.ctx, `DROP TRIGGER batch_replay_force_zero`)
	require.NoError(t, err)
	seq, _, _ = commitHookCheckpoint(t, env.conn, env.id.Runner)
	require.Equal(t, int64(2), seq, "failed higher-sequence replay leaves the stored checkpoint untouched")
	require.Equal(t, int64(4), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r1'`), "failed replay writes nothing")
	// PLAIN-SQL-ERROR decision (round 2): a higher-sequence attached replay
	// whose checkpoint UPDATE is aborted by a trigger surfaces the plain SQL
	// error, NOT ErrBatchProjectionConflict — only the zero-row fence with
	// stored < attempted maps to the conflict sentinel. The same trigger
	// under RAISE(IGNORE) above yields zero rows and the conflict; RAISE(
	// ABORT) yields a real statement error, which must propagate as itself
	// (the no-op path can never mask a failed UPDATE).
	aborted := p
	aborted.Checkpoint = &db.UpdateBatchRunnerCheckpointParams{
		HostID: env.id.Host, RunnerID: env.id.Runner, Sequence: 3,
		EventType: "submit", Final: 1, UpdatedAt: 2,
	}
	_, err = env.conn.ExecContext(env.ctx,
		`CREATE TRIGGER batch_replay_abort_checkpoint BEFORE UPDATE ON batch_runner_checkpoints BEGIN SELECT RAISE(ABORT, 'aborted checkpoint write'); END`)
	require.NoError(t, err)
	_, err = env.store.ReserveIdentity(env.ctx, aborted)
	require.Error(t, err)
	require.False(t, errors.Is(err, session.ErrBatchProjectionConflict),
		"a trigger-aborted checkpoint write is a plain SQL error, not ErrBatchProjectionConflict")
	require.ErrorContains(t, err, "aborted checkpoint write")
	_, err = env.conn.ExecContext(env.ctx, `DROP TRIGGER batch_replay_abort_checkpoint`)
	require.NoError(t, err)
	seq, _, _ = commitHookCheckpoint(t, env.conn, env.id.Runner)
	require.Equal(t, int64(2), seq, "aborted higher-sequence replay leaves the stored checkpoint untouched")
	require.Equal(t, int64(4), commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r1'`), "aborted replay writes nothing")
	// The replay ROOT fence: a caller-nominated RootID that is not the live
	// root is never a replay of this reservation, even with a matching
	// checkpoint identity — refused before the no-op path can consider it.
	// The replay ROOT fence is checked BEFORE the statement too: a mismatched
	// caller-nominated RootID with a HIGHER-than-stored sequence must not be
	// let through by the rows == 1 upsert path — conflict, and the stored
	// checkpoint stays at 2. The checkpoint is COPIED before bumping its
	// sequence so p keeps its own sequence-1 checkpoint for the later cases.
	misroot := p
	misroot.RootID = "r-other"
	misrootCheckpoint := *p.Checkpoint
	misroot.Checkpoint = &misrootCheckpoint
	misroot.Checkpoint.Sequence = 3
	require.Equal(t, int64(1), p.Checkpoint.Sequence, "p keeps its own sequence-1 checkpoint")
	_, err = env.store.ReserveIdentity(env.ctx, misroot)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	seq, _, _ = commitHookCheckpoint(t, env.conn, env.id.Runner)
	require.Equal(t, int64(2), seq, "root-mismatch replay with a higher sequence must not write the checkpoint")
	// The checkpoint identity is fenced BEFORE the statement: a checkpoint
	// naming a foreign host/runner must never reach the table (the upsert
	// would INSERT it and report rows == 1). Conflict, and no row inserted.
	foreignCheckpoint := p
	foreignCheckpoint.Checkpoint = &db.UpdateBatchRunnerCheckpointParams{
		HostID: "other-host", RunnerID: "runner-foreign", Sequence: 3,
		EventType: "submit", Final: 1, UpdatedAt: 2,
	}
	_, err = env.store.ReserveIdentity(env.ctx, foreignCheckpoint)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	var foreignRows int64
	require.NoError(t, env.conn.QueryRowContext(env.ctx,
		`SELECT count(*) FROM batch_runner_checkpoints WHERE host_id = 'other-host' AND runner_id = 'runner-foreign'`).Scan(&foreignRows))
	require.Zero(t, foreignRows, "a foreign-identity checkpoint must never be inserted")
	// Negative coverage — identity fencing survives the no-op path: different
	// input hash (checked before host/runner/definitions), foreign host,
	// foreign runner incarnation on the owning host. Checkpoint-bearing
	// attached mismatches satisfy BOTH contracts: the typed sentinel AND
	// session.ErrBatchProjectionConflict (errors.Join).
	hash := p
	hash.InputHash = "hash-other"
	_, err = env.store.ReserveIdentity(env.ctx, hash)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	foreign := p
	foreign.Host = "h2"
	_, err = env.store.ReserveIdentity(env.ctx, foreign)
	require.ErrorIs(t, err, ErrBatchForeignLiveHost)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	incarnation := p
	incarnation.RunnerID = "runner-old"
	_, err = env.store.ReserveIdentity(env.ctx, incarnation)
	require.ErrorIs(t, err, ErrBatchRunnerMismatch)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	// The checkpoint write fence itself is NOT weakened: a FRESH (non-attach)
	// reservation whose checkpoint sequence is below the stored one touches 0
	// rows and still surfaces ErrBatchProjectionConflict; the failed write
	// rolls the whole reservation back and the stored checkpoint stays at 2.
	fresh := batchStoreTestReservation()
	fresh.Host, fresh.RunnerID = env.id.Host, env.id.Runner
	fresh.RootID, fresh.ToolCallID, fresh.InputHash = "r2", "call-fresh", "hash-fresh"
	fresh.Checkpoint = &db.UpdateBatchRunnerCheckpointParams{
		HostID: env.id.Host, RunnerID: env.id.Runner, Sequence: 1,
		EventType: "submit", Final: 0, UpdatedAt: 3,
	}
	_, err = env.store.ReserveIdentity(env.ctx, fresh)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	seq, _, _ = commitHookCheckpoint(t, env.conn, env.id.Runner)
	require.Equal(t, int64(2), seq, "failed fresh checkpoint write leaves the stored checkpoint untouched")
	require.Zero(t, commitHookCount(t, env.conn, `SELECT count(*) FROM batch_nodes WHERE root_id='r2'`), "failed checkpoint write rolls the whole reservation back")
	// Divergence detection survives: a changed original definition fails.
	// Attached checkpoint-bearing logic mismatches satisfy BOTH contracts:
	// the typed sentinel AND session.ErrBatchProjectionConflict.
	diverge := p
	diverge.Definitions = []db.BatchLogicDefinitionRow{
		batchStoreTestLogicDefinition("r1.1", "a", "[]", "failure()"),
		batchStoreTestLogicDefinition("r1.2", "b", `["a"]`, "needs.a.result == 'completed'"),
	}
	_, err = env.store.ReserveIdentity(env.ctx, diverge)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	// Smuggling the Add leaf's definition into the Submit replay fails too:
	// the replay set is the Submit's own, not the whole durable image.
	smuggled := p
	smuggled.Definitions = append(smuggled.Definitions, batchStoreTestLogicDefinition("r1.3", "c", "[]", ""))
	_, err = env.store.ReserveIdentity(env.ctx, smuggled)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	// Legacy-shaped replay on the live logic root is still refused.
	shadow := p
	shadow.Definitions = nil
	_, err = env.store.ReserveIdentity(env.ctx, shadow)
	require.ErrorIs(t, err, ErrBatchInputMismatch)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	// Fresh-path root fence: the SAME root reserved under a DIFFERENT
	// tool call id misses the live lookup, so the insert path must fence
	// before inserting (never a raw uniqueness error).
	alteredCall := p
	alteredCall.ToolCallID = "call-other"
	_, err = env.store.ReserveIdentity(env.ctx, alteredCall)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	// Node IDs are globally unique: a fresh root nominating an existing
	// DESCENDANT id ("r1.1") is fenced the same way — conflict, not a raw
	// uniqueness error from the insert.
	childCollision := p
	childCollision.ToolCallID = "call-other"
	childCollision.RootID = "r1.1"
	_, err = env.store.ReserveIdentity(env.ctx, childCollision)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	// Same for a DIFFERENT owner reusing the reserved root id: fenced before
	// the insert, without requiring any session row for the new owner.
	alteredOwner := p
	alteredOwner.Owner = "owner-other"
	_, err = env.store.ReserveIdentity(env.ctx, alteredOwner)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	// KNOWN GAP (#345): an identical Submit replay after a NotifyEach Submit
	// that selected a notice conflicts on the already-selected notice row
	// (SelectBatchNodeNotice matches 0 rows); not covered here.
}
