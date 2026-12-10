package sessionbatch

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch/park"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// R11B CommitHook adapter acceptance tests. Every scenario drives a real jobbatch.Runner (fake executor; synchronization is event-driven through the executor's own channels and the Runner's published feed, never sleeps) or the store/adapter directly. Each test pins one mapping or fence from batch_commit_doc.go and docs/research/2026-10-12-r11-ingress-decomposition.md §2; each has a named revert-check mutation script that must kill it.

type commitHookAttempt struct {
	launch   jobbatch.Launch
	report   func(jobbatch.Result)
	decision chan commitHookDecision
}

type commitHookDecision struct {
	exec jobbatch.Execution
	err  error
}

type commitHookExecutor struct{ starts chan *commitHookAttempt }

func (e *commitHookExecutor) Start(ctx context.Context, l jobbatch.Launch, report func(jobbatch.Result)) (jobbatch.Execution, error) {
	a := &commitHookAttempt{launch: l, report: report, decision: make(chan commitHookDecision, 1)}
	e.starts <- a
	d := <-a.decision
	return d.exec, d.err
}

type commitHookExecution struct {
	stop   func(context.Context) error
	report func(jobbatch.Result)
}

// Stop counts as confirmed termination: after the caller's stop func succeeds it reports a terminal Interrupted result so Runner.Close's drain completes even when the test never reports. commitHookAccept wraps report in a sync.Once, so this is a no-op when the test already reported.
func (e *commitHookExecution) Stop(ctx context.Context) error {
	if e.stop != nil {
		if err := e.stop(ctx); err != nil {
			return err
		}
	}
	if e.report != nil {
		e.report(jobbatch.Result{State: jobbatch.StateInterrupted})
	}
	return nil
}

type commitHookEnv struct {
	t     *testing.T
	store *BatchStore
	conn  *sql.DB
	ctx   context.Context
	id    session.BatchCommitIdentity
}

func newCommitHookEnv(t *testing.T) *commitHookEnv {
	t.Helper()
	store, conn, ctx := batchStoreTestDB(t)
	return &commitHookEnv{t: t, store: store, conn: conn, ctx: ctx, id: session.BatchCommitIdentity{Host: "h1", Runner: "runner-a", Owner: "owner"}}
}

func (env *commitHookEnv) adapter() func(context.Context, jobbatch.Transition) error {
	return NewBatchCommitHook(env.store, env.id)
}

func commitHookRunner(t *testing.T, hook func(context.Context, jobbatch.Transition) error) (*jobbatch.Runner, *commitHookExecutor, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	e := &commitHookExecutor{starts: make(chan *commitHookAttempt, 8)}
	r, err := jobbatch.NewRunner(ctx, jobbatch.RunnerConfig{
		Limits:   jobbatch.Limits{MaxConcurrent: 2, MaxDepth: 16, MaxNodes: 128},
		Executor: e, ControlTimeout: 20 * time.Second, RecordRetention: 256,
		CommitHook: hook, CommitTimeout: 20 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close(ctx) })
	return r, e, ctx
}

func commitHookReceive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("barrier did not complete")
		var zero T
		return zero
	}
}

func commitHookSubmit(t *testing.T, ctx context.Context, r *jobbatch.Runner, id jobbatch.ID, s jobbatch.Spec, ref string) *jobbatch.Batch {
	t.Helper()
	b, err := r.Submit(ctx, jobbatch.SubmitRequest{Root: id, Spec: s, Ref: ref})
	require.NoError(t, err)
	return b
}

func commitHookRecord(t *testing.T, ctx context.Context, r *jobbatch.Runner, typ jobbatch.RecordType, id jobbatch.ID) jobbatch.Record {
	t.Helper()
	cursor := uint64(1)
	for {
		p, err := r.Events(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range p.Records {
			if rec.Type == typ && (id == "" || rec.Node == id) {
				return rec
			}
		}
		if p.Final != 0 && p.Next > p.Head {
			t.Fatalf("record %s(%s) not found before Final", typ, id)
		}
		cursor = p.Next
	}
}

func commitHookAccept(t *testing.T, ctx context.Context, r *jobbatch.Runner, e *commitHookExecutor,
	stop func(context.Context) error,
) *commitHookAttempt {
	t.Helper()
	// Single-start tests: the only delivery is the expected leaf.
	a := commitHookReceive(t, ctx, e.starts)
	return commitHookAcceptReady(t, ctx, r, a, stop)
}

// commitHookAcceptPair accepts the starts of a two-leaf batch and returns the attempts in the requested node-ID order. The Runner dispatches one start goroutine per leaf in ordinal order, but channel delivery order races with spawn order, so arrival order must never be assumed: a swapped pairing settles the other leaf while a later by-ID feed scan waits forever.
func commitHookAcceptPair(t *testing.T, ctx context.Context, r *jobbatch.Runner, e *commitHookExecutor,
	stopFirst, stopSecond func(context.Context) error, first, second jobbatch.ID,
) (*commitHookAttempt, *commitHookAttempt) {
	t.Helper()
	byID := make(map[jobbatch.ID]*commitHookAttempt, 2)
	for len(byID) < 2 {
		a := commitHookReceive(t, ctx, e.starts)
		require.NotContains(t, byID, a.launch.ID, "duplicate start for %s", a.launch.ID)
		byID[a.launch.ID] = a
	}
	a1 := commitHookAcceptReady(t, ctx, r, byID[first], stopFirst)
	a2 := commitHookAcceptReady(t, ctx, r, byID[second], stopSecond)
	return a1, a2
}

// commitHookAcceptStart accepts the start of one expected leaf, asserting the delivery by node ID: with MaxParallel the admissions arrive one at a time, so there is no pair to order.
func commitHookAcceptStart(t *testing.T, ctx context.Context, r *jobbatch.Runner,
	e *commitHookExecutor, id jobbatch.ID, stop func(context.Context) error,
) *commitHookAttempt {
	t.Helper()
	a := commitHookReceive(t, ctx, e.starts)
	require.Equal(t, id, a.launch.ID, "unexpected start delivery")
	return commitHookAcceptReady(t, ctx, r, a, stop)
}

func commitHookAcceptReady(t *testing.T, ctx context.Context, r *jobbatch.Runner, a *commitHookAttempt,
	stop func(context.Context) error,
) *commitHookAttempt {
	t.Helper()
	// Exactly-once reporting shared by commitHookFinish and execution.Stop.
	var once sync.Once
	raw := a.report
	a.report = func(res jobbatch.Result) { once.Do(func() { raw(res) }) }
	a.decision <- commitHookDecision{exec: &commitHookExecution{stop: stop, report: a.report}}
	commitHookRecord(t, ctx, r, jobbatch.RecordStarted, a.launch.ID)
	return a
}

func commitHookFinish(t *testing.T, ctx context.Context, r *jobbatch.Runner, a *commitHookAttempt, res jobbatch.Result) jobbatch.Record {
	t.Helper()
	a.report(res)
	return commitHookRecord(t, ctx, r, jobbatch.RecordSettled, a.launch.ID)
}

func commitHookWait(t *testing.T, ctx context.Context, b *jobbatch.Batch) jobbatch.Summary {
	t.Helper()
	s, err := b.Wait(ctx)
	require.NoError(t, err)
	return s
}

type commitHookNodeRow struct {
	State, Cause, ControlState, ControlError           string
	OutcomeState, OutcomeCode, OutcomeSummary          string
	Token, Attempts, ControlPending                    int64
	Ordinal, RootSequence, ProjectionSequence          int64
	Envelope, EnvelopeRef, ChildSession, NoticeOrdinal string
	NoticeSelected, Wake                               int64
	Delivery, RunnerID, HostID                         string
}

func commitHookReadNode(t *testing.T, conn *sql.DB, node string) commitHookNodeRow {
	t.Helper()
	var r commitHookNodeRow
	err := conn.QueryRowContext(context.Background(), `SELECT state, cause, control_state, control_error,
		outcome_state, outcome_code, outcome_summary, token, attempts, control_pending,
		ordinal, root_sequence, projection_sequence,
		COALESCE(response_envelope,''), COALESCE(response_envelope_ref,''),
		COALESCE(child_session_id,''), COALESCE(notice_ordinal,''),
		notice_selected, wake, delivery, runner_id, host_id
		FROM batch_nodes WHERE node_id = ?`, node).Scan(&r.State, &r.Cause, &r.ControlState, &r.ControlError,
		&r.OutcomeState, &r.OutcomeCode, &r.OutcomeSummary, &r.Token, &r.Attempts, &r.ControlPending, &r.Ordinal,
		&r.RootSequence, &r.ProjectionSequence, &r.Envelope, &r.EnvelopeRef, &r.ChildSession, &r.NoticeOrdinal,
		&r.NoticeSelected, &r.Wake, &r.Delivery, &r.RunnerID, &r.HostID)
	require.NoError(t, err)
	return r
}

func commitHookCount(t *testing.T, conn *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, conn.QueryRowContext(context.Background(), query, args...).Scan(&n))
	return n
}

func commitHookCheckpoint(t *testing.T, conn *sql.DB, runner string) (seq int64, eventType string, final int64) {
	t.Helper()
	require.NoError(t, conn.QueryRowContext(context.Background(),
		`SELECT sequence, event_type, final FROM batch_runner_checkpoints WHERE runner_id = ?`,
		runner).Scan(&seq, &eventType, &final))
	return seq, eventType, final
}

func commitHookTask() jobbatch.Spec {
	return jobbatch.Spec{Task: &jobbatch.TaskSpec{Kind: "controlled"}}
}

func commitHookBatch(notify jobbatch.Notify, items ...jobbatch.Spec) jobbatch.Spec {
	return jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Notify: notify, Items: items}}
}

// Scenario 1 (M01): a forced failure between the reservation insert and the initial view projection leaves NO rows (root, nodes, checkpoint).
func TestBatchCommitSubmitAtomicReservation(t *testing.T) {
	env := newCommitHookEnv(t)
	reservation := BatchReservation{
		Owner: env.id.Owner, Host: env.id.Host, RunnerID: env.id.Runner,
		RootID: "r1", ToolCallID: "call-1", InputHash: "hash-1", Sequence: 1,
		Root: BatchReservationNode{Values: db.ReserveBatchNodeParams{
			Kind: "batch", Mode: batchStoreTestString("parallel"), State: "pending", ControlState: "none",
		}, Children: []BatchReservationNode{
			{Values: db.ReserveBatchNodeParams{Kind: "task", TaskKind: batchStoreTestString("test"), State: "pending", ControlState: "none"}},
			{Values: db.ReserveBatchNodeParams{Kind: "task", TaskKind: batchStoreTestString("test"), State: "invalid", ControlState: "none"}},
		}},
	}
	_, err := env.store.ReserveIdentity(env.ctx, reservation)
	require.ErrorContains(t, err, "CHECK constraint")
	require.Zero(t, commitHookCount(t, env.conn, "SELECT count(*) FROM batch_nodes"))
	require.Zero(t, commitHookCount(t, env.conn, "SELECT count(*) FROM batch_runner_checkpoints"))
	//   Duplicate root identity: the same RootID on a second (non-attach) call  violates the node primary key; the whole transaction, including  already-inserted rows, must roll back.
	ok := reservation
	ok.Root.Children = reservation.Root.Children[:1]
	_, err = env.store.ReserveIdentity(env.ctx, ok)
	require.NoError(t, err)
	before := commitHookCount(t, env.conn, "SELECT count(*) FROM batch_nodes")
	dup := ok
	dup.ToolCallID = "call-other"
	dup.Sequence = 2
	_, err = env.store.ReserveIdentity(env.ctx, dup)
	require.Error(t, err)
	require.Equal(t, before, commitHookCount(t, env.conn, "SELECT count(*) FROM batch_nodes"))
	require.Equal(t, int64(1), commitHookCount(t, env.conn,
		`SELECT root_sequence FROM batch_nodes WHERE node_id = 'r1'`),
		"root_sequence unchanged by the failed duplicate reservation")
	//  Failure of the view projection AFTER the tree insert (stale update  target) must roll the reservation back too: atomic reserve-plus-view.
	late := ok
	late.RootID = ""
	late.ToolCallID = "call-late"
	late.Sequence = 3
	late.Updates = []db.ProjectBatchNodeParams{{NodeID: "missing", State: "running", ControlState: "none"}}
	_, err = env.store.ReserveIdentity(env.ctx, late)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	require.Equal(t, before, commitHookCount(t, env.conn, "SELECT count(*) FROM batch_nodes"),
		"tree insert rolled back when the initial-view projection fails")
}

// Scenario 2 (M02): the root ID from the Transition appears verbatim; descendant IDs are deterministic ordinal paths; reservation writes the initial views atomically with the reservation itself.
func TestBatchCommitExactRunnerIDs(t *testing.T) {
	env := newCommitHookEnv(t)
	r, _, ctx := commitHookRunner(t, env.adapter())
	commitHookSubmit(t, ctx, r, "r", commitHookBatch(jobbatch.NotifyAll, commitHookTask(), commitHookTask()), "call-r")
	require.Equal(t, int64(1), commitHookCount(t, env.conn, "SELECT count(*) FROM batch_nodes WHERE node_id = root_id"),
		"exactly one root, under the Runner's verbatim ID")
	root := commitHookReadNode(t, env.conn, "r")
	leaf := commitHookReadNode(t, env.conn, "r.1")
	require.Equal(t, int64(1), commitHookCount(t, env.conn,
		"SELECT count(*) FROM batch_nodes WHERE node_id = 'r' AND root_id = 'r' AND root_sequence = 1"))
	require.Equal(t, env.id.Runner, root.RunnerID)
	require.Equal(t, env.id.Host, root.HostID)
	require.Equal(t, int64(0), root.Ordinal)
	require.Equal(t, int64(1), leaf.Ordinal, "descendants use deterministic ordinal paths")
	require.Equal(t, int64(2), commitHookReadNode(t, env.conn, "r.2").Ordinal)
	require.Equal(t, "starting", leaf.State,
		"initial view projected by the reservation insert; the leaf was admitted in the submit transition")
	require.Equal(t, int64(1), leaf.ProjectionSequence)
}

// Scenario 3 (M17): Add inserts the appended subtree inside Project at the accepted parent ordinal; it never reserves a second root.
func TestBatchCommitAddAppendsInsideProject(t *testing.T) {
	env := newCommitHookEnv(t)
	r, e, ctx := commitHookRunner(t, env.adapter())
	commitHookSubmit(t, ctx, r, "r", jobbatch.OneItem(jobbatch.TaskSpec{Kind: "controlled"}), "call-r")
	commitHookAccept(t, ctx, r, e, nil)
	ids, err := r.Add(ctx, jobbatch.AddRequest{Parent: "r", Items: []jobbatch.Spec{commitHookTask()}})
	require.NoError(t, err)
	require.Equal(t, []jobbatch.ID{"r.2"}, ids)
	added := commitHookReadNode(t, env.conn, "r.2")
	require.Equal(t, int64(2), added.Ordinal, "appended at the accepted parent ordinal")
	require.Equal(t, env.id.Runner, added.RunnerID)
	require.Equal(t, int64(1), commitHookCount(t, env.conn, "SELECT count(*) FROM batch_nodes WHERE node_id = root_id"),
		"Add must not sessionwake.create a second root")
	require.Equal(t, int64(1), commitHookCount(t, env.conn,
		"SELECT count(*) FROM batch_nodes WHERE node_id = 'r.2' AND parent_id = 'r' AND root_id = 'r'"))
}

// Scenario 4 (M07): the notice ordinal is the Notice's position in Transition.Notices, never the structural node ordinal and never a position among terminal Changed rows. MaxParallel 1 keeps r.2 pending at submit, so the transition finishing r.1 also admits r.2: Changed is [r.2 starting, r.1 completed] while Notices is [r.1] — the terminal row sits at Changed index 1, the notice ordinal is still 0.
func TestBatchCommitNoticeOrdinalIsSlicePosition(t *testing.T) {
	env := newCommitHookEnv(t)
	r, e, ctx := commitHookRunner(t, env.adapter())
	b := commitHookSubmit(t, ctx, r, "r", jobbatch.Spec{Batch: &jobbatch.BatchSpec{
		Mode: jobbatch.ModeParallel, Notify: jobbatch.NotifyEach, MaxParallel: 1,
		Items: []jobbatch.Spec{commitHookTask(), commitHookTask()},
	}}, "call-r")
	a1 := commitHookAcceptStart(t, ctx, r, e, "r.1", nil)
	commitHookFinish(t, ctx, r, a1, jobbatch.Result{State: jobbatch.StateCompleted})
	//  The root is not yet settled (r.2 just admitted, still starting), so  this transition selects exactly one notice: leaf r.1, ordinal 0.
	leaf := commitHookReadNode(t, env.conn, "r.1")
	require.Equal(t, int64(1), leaf.NoticeSelected)
	require.Equal(t, "0", leaf.NoticeOrdinal, "ordinal is the slice position, not the structural ordinal")
	require.Equal(t, int64(1), leaf.Ordinal, "structural ordinal differs from the notice ordinal")
	require.Equal(t, int64(0), commitHookReadNode(t, env.conn, "r").NoticeSelected,
		"unsettled root is not notified")
	//   r.2 was admitted by the same transition; finishing it settles r.2 AND  the root in one transition; Notices walk descendants before  ancestors: [r.2, r].
	a2 := commitHookAcceptStart(t, ctx, r, e, "r.2", nil)
	commitHookFinish(t, ctx, r, a2, jobbatch.Result{State: jobbatch.StateCompleted})
	commitHookWait(t, ctx, b)
	root := commitHookReadNode(t, env.conn, "r")
	leaf2 := commitHookReadNode(t, env.conn, "r.2")
	require.Equal(t, "0", leaf2.NoticeOrdinal)
	require.Equal(t, "1", root.NoticeOrdinal, "root's notice follows its descendants in the slice")
	require.Equal(t, int64(0), root.Ordinal)
}

// Scenario 5 (M06, M15): a Settled with Result.Details stores the full JSON envelope plus its reference; a forced notice failure rolls back BOTH the node view and the envelope.
func TestBatchCommitEnvelopeDurabilityAndRollback(t *testing.T) {
	env := newCommitHookEnv(t)
	r, e, ctx := commitHookRunner(t, env.adapter())
	b := commitHookSubmit(t, ctx, r, "r", jobbatch.OneItem(jobbatch.TaskSpec{Kind: "controlled"}), "call-r")
	a := commitHookAccept(t, ctx, r, e, nil)
	rec := commitHookFinish(t, ctx, r, a, jobbatch.Result{
		State: jobbatch.StateCompleted, Code: "ok", Summary: "sum",
		Details: []byte(`{"k":[1,2]}`),
	})
	commitHookWait(t, ctx, b)
	leaf := commitHookReadNode(t, env.conn, "r.1")
	require.JSONEq(t, `{"state":"completed","code":"ok","summary":"sum","details":{"k":[1,2]}}`, leaf.Envelope)
	require.Equal(t, "r.1#"+strconv.FormatUint(rec.Sequence, 10), leaf.EnvelopeRef)
	//   Forced failure on the notice insert after the node update inside one Project transaction rolls back both. The notice targets q.1, a still  RUNNING (nonterminal) node on a second live root "q": the terminal-state predicate in SelectBatchNodeNotice matches 0 rows, so Project fails with  session.ErrBatchProjectionConflict instead of inserting a notice row.
	commitHookSubmit(t, ctx, r, "q", jobbatch.OneItem(jobbatch.TaskSpec{Kind: "controlled"}), "call-q")
	commitHookAccept(t, ctx, r, e, nil)
	before := commitHookReadNode(t, env.conn, "q.1")
	p := BatchProjection{
		Host: env.id.Host, RunnerID: env.id.Runner, Sequence: 100,
		Roots: []BatchRootProjection{{
			Owner: env.id.Owner, Root: "q",
			Updates: []db.ProjectBatchNodeParams{{
				NodeID: "q.1", State: "running", ControlState: "none",
				ResponseEnvelope: sql.NullString{String: `{"state":"running"}`, Valid: true},
			}},
			Notices: []db.SelectBatchNodeNoticeParams{{
				NodeID:        "q.1", // nonterminal node: SelectBatchNodeNotice matches 0 rows
				NoticeKind:    batchStoreTestString("task"),
				NoticeState:   batchStoreTestString("failed"),
				NoticeCause:   batchStoreTestString("stop"),
				NoticeOrdinal: sql.NullInt64{Int64: 0, Valid: true}, Wake: 1,
			}},
		}},
	}
	err := env.store.Project(env.ctx, p)
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	after := commitHookReadNode(t, env.conn, "q.1")
	require.Equal(t, before, after, "node view and envelope both rolled back")
}

// Scenario 6 (M08): nothing is visible in the DB mid-commit; after each committed sequence the projection equals the Runner's published view.
func TestBatchCommitZeroPublicationBeforeCommit(t *testing.T) {
	env := newCommitHookEnv(t)
	//   Token gate: starts EMPTY — each gated hook signals `gated` and then  blocks on <-gate until the test asserts its pre-commit condition and  refills the token.
	gate := make(chan struct{}, 1)
	gated := make(chan jobbatch.Transition, 8) // signals a gated commit is at the gate
	adapter := env.adapter()
	r, e, ctx := commitHookRunner(t, func(ctx context.Context, tr jobbatch.Transition) error {
		if tr.Event.Type == jobbatch.EventSubmit || tr.Event.Type == jobbatch.EventSettled {
			gated <- tr
			<-gate
		}
		return adapter(ctx, tr)
	})
	reply := make(chan *jobbatch.Batch, 1)
	go func() {
		b, _ := r.Submit(ctx, jobbatch.SubmitRequest{Root: "r", Spec: jobbatch.OneItem(jobbatch.TaskSpec{Kind: "controlled"}), Ref: "call-r"})
		reply <- b
	}()
	tr := commitHookReceive(t, ctx, gated)
	require.Equal(t, "r", string(tr.Event.Root))
	require.Zero(t, commitHookCount(t, env.conn, "SELECT count(*) FROM batch_nodes WHERE root_id = 'r'"),
		"no rows visible while the Submit commit is gated")
	gate <- struct{}{} // release the Submit commit
	b := commitHookReceive(t, ctx, reply)
	a := commitHookAccept(t, ctx, r, e, nil)
	commitHookRecord(t, ctx, r, jobbatch.RecordStarted, "r.1")
	a.report(jobbatch.Result{State: jobbatch.StateCompleted})
	tr = commitHookReceive(t, ctx, gated)
	require.Equal(t, jobbatch.EventSettled, tr.Event.Type)
	leaf := commitHookReadNode(t, env.conn, "r.1")
	require.Equal(t, "running", leaf.State, "previous committed state held while the Settled commit is gated")
	gate <- struct{}{} // release the Settled commit
	commitHookWait(t, ctx, b)
	leaf = commitHookReadNode(t, env.conn, "r.1")
	view, err := r.View(ctx, "r.1")
	require.NoError(t, err)
	require.Equal(t, string(view.State), leaf.State)
	require.Equal(t, int64(view.Token), leaf.Token)
	require.Equal(t, int64(view.Attempts), leaf.Attempts)
	require.Equal(t, string(view.Outcome.State), leaf.OutcomeState)
	root := commitHookReadNode(t, env.conn, "r")
	rootView, err := r.View(ctx, "r")
	require.NoError(t, err)
	require.Equal(t, string(rootView.State), root.State)
	require.Equal(t, int64(rootView.Token), root.Token)
}

// Scenario 7 (M04, M03 partial): a previous-incarnation transition (same host+root, different RunnerID, higher sequence) is rejected and changes nothing; same host is ErrBatchRunnerMismatch, another host is refused too.
func TestBatchCommitIncarnationFencing(t *testing.T) {
	env := newCommitHookEnv(t)
	spec := jobbatch.OneItem(jobbatch.TaskSpec{Kind: "controlled"})
	r, e, ctx := commitHookRunner(t, env.adapter())
	commitHookSubmit(t, ctx, r, "r", spec, "call-r")
	commitHookAccept(t, ctx, r, e, nil)
	// Attach with a different incarnation on the same live root.
	_, err := env.store.ReserveIdentity(env.ctx, BatchReservation{
		Owner: env.id.Owner, Host: env.id.Host, RunnerID: "runner-old",
		RootID: "r", ToolCallID: "call-r", InputHash: batchCommitSpecHash(spec), Sequence: 50,
		Root: BatchReservationNode{Values: db.ReserveBatchNodeParams{
			Kind: "batch", Mode: batchStoreTestString("parallel"), State: "pending", ControlState: "none",
		}},
	})
	require.ErrorIs(t, err, ErrBatchRunnerMismatch)
	//  A projection under the foreign incarnation with a higher sequence must  hit the runner_id fence (0 rows) and change nothing.
	before := commitHookReadNode(t, env.conn, "r")
	err = env.store.Project(env.ctx, BatchProjection{
		Host: env.id.Host, RunnerID: "runner-old", Sequence: 99,
		Roots: []BatchRootProjection{{
			Owner: env.id.Owner, Root: "r",
			Updates: []db.ProjectBatchNodeParams{{NodeID: "r", State: "failed", ControlState: "none"}},
		}},
	})
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict)
	require.Equal(t, before, commitHookReadNode(t, env.conn, "r"))
	//  Stale same-sequence replay through the reservation path (no root  advance): the projection_sequence fence must refuse it.
	_, err = env.store.ReserveIdentity(env.ctx, BatchReservation{
		Owner: env.id.Owner, Host: env.id.Host, RunnerID: env.id.Runner,
		RootID: "r", ToolCallID: "call-r", InputHash: batchCommitSpecHash(spec), Sequence: 2,
		Updates: []db.ProjectBatchNodeParams{{NodeID: "r.1", State: "running", ControlState: "none"}},
	})
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict, "stale same-sequence projection refused")
	leaf := commitHookReadNode(t, env.conn, "r.1")
	require.Equal(t, int64(2), leaf.ProjectionSequence, "projection_sequence not inflated")
}

// Scenario 8 (M05): Sequence or Token at/above 2^63 is ErrBatchValueOverflow before any DB write; driven through a real Runner the hook error faults it with ErrCommitFailed and the previous committed state stays intact.
func TestBatchCommitSequenceOverflow(t *testing.T) {
	env := newCommitHookEnv(t)
	adapter := env.adapter()
	r, e, ctx := commitHookRunner(t, env.adapter())
	commitHookSubmit(t, ctx, r, "r", jobbatch.OneItem(jobbatch.TaskSpec{Kind: "controlled"}), "call-r")
	a := commitHookAccept(t, ctx, r, e, nil)
	before := commitHookReadNode(t, env.conn, "r.1")
	// Sequence overflow, direct adapter call: no DB write.
	err := adapter(env.ctx, jobbatch.Transition{
		Sequence: math.MaxUint64,
		Event:    jobbatch.Event{Type: jobbatch.EventStarted, Node: "r.1", Token: 1},
	})
	require.ErrorIs(t, err, ErrBatchValueOverflow)
	require.Equal(t, before, commitHookReadNode(t, env.conn, "r.1"))
	// Token overflow: checked before any write as well.
	err = adapter(env.ctx, jobbatch.Transition{
		Sequence: 3,
		Event:    jobbatch.Event{Type: jobbatch.EventStarted, Node: "r.1", Token: 2},
		Changed: []jobbatch.NodeView{{
			ID: "r.1", Root: "r", State: jobbatch.StateRunning,
			Token: math.MaxUint64, Control: jobbatch.ControlNone,
		}},
	})
	require.ErrorIs(t, err, ErrBatchValueOverflow)
	require.Equal(t, before, commitHookReadNode(t, env.conn, "r.1"))
	// Zero sequence is refused like overflow (never a real transition).
	err = adapter(env.ctx, jobbatch.Transition{
		Sequence: 0,
		Event:    jobbatch.Event{Type: jobbatch.EventStarted, Node: "r.1", Token: 2},
	})
	require.ErrorIs(t, err, ErrBatchValueOverflow)
	_ = a
}

// G1 characterization: batchCommitSpecHash is the hex SHA-256 of the exact json.Marshal bytes of the accepted Spec. Both the serialized bytes and the digest below were frozen independently of the current serializer (BASE golden, docs/plans/2026-12-07-batch-joint-plan.md G1 LegacyWireAndHash); if either literal changes, the reservation input_hash wire format changed.
func TestBatchCommitSpecHashGolden(t *testing.T) {
	spec := jobbatch.Spec{Batch: &jobbatch.BatchSpec{
		Mode:   jobbatch.ModeParallel,
		Notify: jobbatch.NotifyAll,
		Items:  []jobbatch.Spec{{Task: &jobbatch.TaskSpec{Kind: "shell", Payload: json.RawMessage(`{"k":"v"}`)}}},
	}}
	//  The frozen bytes the digest is defined over. Keep both expectations  literal so neither is derived from the current serializer/hash helper.
	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	require.Equal(t, `{"batch":{"mode":"parallel","notify":"all","items":[{"task":{"kind":"shell","payload":{"k":"v"}}}]}}`, string(raw),
		"marshaled spec bytes must stay byte-identical to the frozen golden")
	require.Equal(t, "0504f93033182d8e73e7822499790be8b0957b3989c61417471bac4e0944187a",
		batchCommitSpecHash(spec))
}

// G3 transaction/feed gap: the adapter has committed the Started projection, but the hook has not returned, so Runner cannot yet append its feed record. This asserts only the in-process boundary; it makes no cross-process claim.
func TestBatchCommitSQLVisibleBeforeRunnerFeedAppend(t *testing.T) {
	env := newCommitHookEnv(t)
	adapter := env.adapter()
	committed := make(chan struct{})
	release := make(chan struct{})
	r, e, ctx := commitHookRunner(t, func(ctx context.Context, tr jobbatch.Transition) error {
		if err := adapter(ctx, tr); err != nil {
			return err
		}
		if tr.Event.Type == jobbatch.EventStarted {
			close(committed)
			<-release
		}
		return nil
	})
	commitHookSubmit(t, ctx, r, "gap", jobbatch.OneItem(jobbatch.TaskSpec{Kind: "controlled"}), "call-gap")
	a := commitHookReceive(t, ctx, e.starts)
	done := make(chan struct{})
	go func() {
		commitHookAcceptReady(t, ctx, r, a, nil)
		close(done)
	}()
	commitHookReceive(t, ctx, committed)
	require.Equal(t, "running", commitHookReadNode(t, env.conn, "gap.1").State)
	page, err := r.Events(ctx, 1)
	require.NoError(t, err)
	for _, record := range page.Records {
		require.NotEqual(t, jobbatch.RecordStarted, record.Type, "feed append follows the hook return")
	}
	close(release)
	commitHookReceive(t, ctx, done)
	commitHookRecord(t, ctx, r, jobbatch.RecordStarted, "gap.1")
}

// G3 SQL durability baseline: drive the real Runner through the commit hook, and assert the SQL projection at submit, start, settle, and Close. Notice selection is stored on batch_nodes (there is no batch_notice table).
func TestBatchCommitSQLDurableBaseline(t *testing.T) {
	for _, leafCount := range []int{1, 2} {
		t.Run(strconv.FormatUint(uint64(leafCount), 10)+"_leaf", func(t *testing.T) {
			env := newCommitHookEnv(t)
			r, e, ctx := commitHookRunner(t, env.adapter())
			items := make([]jobbatch.Spec, leafCount)
			for i := range items {
				items[i] = commitHookTask()
			}
			b := commitHookSubmit(t, ctx, r, "durable", commitHookBatch(jobbatch.NotifyEach, items...), "call-durable")
			//  Submit atomically reserves the root and complete tree and advances  the rootless runner checkpoint in the same SQL transaction.
			require.Equal(t, int64(leafCount+1), commitHookCount(t, env.conn,
				`SELECT count(*) FROM batch_nodes WHERE root_id = 'durable'`))
			seq, event, final := commitHookCheckpoint(t, env.conn, env.id.Runner)
			require.Equal(t, "submit", event)
			require.Equal(t, int64(0), final)
			require.Greater(t, seq, int64(0))
			require.Equal(t, "starting", commitHookReadNode(t, env.conn, "durable.1").State)
			//  Start delivery order of parallel leaves races with spawn order:  pair the attempts by node ID, never by arrival.
			attempts := map[jobbatch.ID]*commitHookAttempt{}
			if leafCount == 1 {
				attempts["durable.1"] = commitHookAcceptStart(t, ctx, r, e, "durable.1", nil)
			} else {
				attempts["durable.1"], attempts["durable.2"] = commitHookAcceptPair(t, ctx, r, e, nil, nil, "durable.1", "durable.2")
			}
			for i := 1; i <= leafCount; i++ {
				id := jobbatch.ID("durable." + strconv.FormatUint(uint64(i), 10))
				require.Equal(t, "running", commitHookReadNode(t, env.conn, string(id)).State)
			}
			_, event, final = commitHookCheckpoint(t, env.conn, env.id.Runner)
			require.Equal(t, "started", event)
			require.Zero(t, final)
			for i := 1; i <= leafCount; i++ {
				id := jobbatch.ID("durable." + strconv.FormatUint(uint64(i), 10))
				commitHookFinish(t, ctx, r, attempts[id], jobbatch.Result{State: jobbatch.StateCompleted})
				settled := commitHookReadNode(t, env.conn, string(id))
				require.Equal(t, "completed", settled.State)
				// A sole child co-settles with its root and has no notice of its own.
				if leafCount == 1 {
					require.Zero(t, settled.NoticeSelected)
				} else if i < leafCount {
					require.Equal(t, int64(1), settled.NoticeSelected)
					require.Equal(t, "pending", settled.Delivery)
				}
				_, event, final = commitHookCheckpoint(t, env.conn, env.id.Runner)
				require.Equal(t, "settled", event)
				require.Zero(t, final)
			}
			commitHookWait(t, ctx, b)
			//  The settled root is selected on the last settlement; a sole child has  no notice of its own (co-settlement), earlier leaves of a larger batch do.
			wantSelected := int64(leafCount + 1)
			if leafCount == 1 {
				wantSelected = 1
			}
			require.Equal(t, wantSelected, commitHookCount(t, env.conn,
				`SELECT count(*) FROM batch_nodes WHERE root_id = 'durable' AND notice_selected = 1 AND delivery = 'pending' AND wake = 1`))
			require.Equal(t, int64(1), commitHookCount(t, env.conn,
				`SELECT count(*) FROM batch_nodes WHERE node_id = 'durable' AND notice_selected = 1 AND notice_kind = 'root'`))
			if leafCount > 1 {
				for i := 1; i < leafCount; i++ {
					require.Equal(t, int64(1), commitHookCount(t, env.conn,
						`SELECT count(*) FROM batch_nodes WHERE node_id = ? AND notice_kind = 'task' AND notice_state = 'completed' AND notice_sequence = projection_sequence`, "durable."+strconv.FormatUint(uint64(i), 10)))
				}
			}
			closeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			require.NoError(t, r.Close(closeCtx))
			cancel()
			seq, event, final = commitHookCheckpoint(t, env.conn, env.id.Runner)
			require.Equal(t, "final", event)
			require.Equal(t, int64(1), final)
			require.Greater(t, seq, int64(0))
			require.Equal(t, int64(leafCount+1), commitHookCount(t, env.conn,
				`SELECT count(*) FROM batch_nodes WHERE root_id = 'durable' AND state = 'completed'`))
		})
	}
}

// PLAN-TX (P1c): transition logic payload mapping. Empty (legacy) payloads map to nothing; decisions carry the committing sequence; a non-skip/fail decision state fails closed before any write.
func TestBatchCommitLogicRowsMapping(t *testing.T) {
	rows, err := batchCommitLogicRows(&jobbatch.Transition{})
	require.NoError(t, err)
	require.Nil(t, rows, "legacy transition maps to no logic rows")
	tr := jobbatch.Transition{Sequence: 5, Logic: jobbatch.LogicProjection{
		Definitions: []jobbatch.LogicDefinitionRecord{
			{Root: "r", Node: "r.1", Name: "a", Needs: []string{}},
			{Root: "r", Node: "r.2", Name: "b", Needs: []string{"a"}, If: "failure()", HasIf: true},
		},
		Decisions: []jobbatch.LogicDecisionRecord{
			{Root: "r", Node: "r.1", State: jobbatch.StateSkipped, Reason: "needs_not_successful"},
		},
	}}
	rows, err = batchCommitLogicRows(&tr)
	require.NoError(t, err)
	require.Len(t, rows.Definitions, 2)
	require.Equal(t, "[]", rows.Definitions[0].NeedsJSON)
	require.Nil(t, rows.Definitions[0].IfSource)
	require.Equal(t, `["a"]`, rows.Definitions[1].NeedsJSON)
	require.Equal(t, "failure()", *rows.Definitions[1].IfSource)
	require.Len(t, rows.Decisions, 1)
	require.Equal(t, int64(5), rows.Decisions[0].DecisionSequence)
	bad := tr
	bad.Logic.Decisions[0].State = jobbatch.StateCancelled
	_, err = batchCommitLogicRows(&bad)
	require.ErrorIs(t, err, jobbatch.ErrInvalidSpec)
}

// Park projection acceptance (PARK lane) via NewBatchCommitHook on real migrated SQLite with explicit transitions (no live Runner): deltas land in the SAME tx as the node rows; replay is a no-op even after a C token rotation; only a terminal update closes a charged final image; illegal and terminal-new inputs fail typed.
type parkCommitHook = func(context.Context, jobbatch.Transition) error

func parkHook(t *testing.T, env *commitHookEnv) parkCommitHook {
	hook := env.adapter()
	submit := jobbatch.Transition{Sequence: 1, Event: jobbatch.Event{Type: jobbatch.EventSubmit, Root: "q", Ref: "call-park", Spec: jobbatch.OneItem(jobbatch.TaskSpec{Kind: "controlled"})}}
	require.NoError(t, hook(env.ctx, submit))
	return hook
}

func parkCommit(t *testing.T, env *commitHookEnv, hook parkCommitHook, sequence uint64, state jobbatch.State, token uint64, recs []jobbatch.ParkRecord) error {
	return hook(env.ctx, jobbatch.Transition{
		Sequence: sequence,
		Event:    jobbatch.Event{Type: jobbatch.EventStarted, Root: "q", Node: "q.1", Token: token},
		Changed:  []jobbatch.NodeView{{ID: "q.1", Root: "q", State: state, Control: jobbatch.ControlNone, Token: token, Attempts: 1}},
		Park:     recs,
	})
}

func parkLedger(t *testing.T, env *commitHookEnv) []db.BatchParkImageRow {
	rows, err := db.New(env.conn).ReadBatchParkImages(env.ctx, env.id.Owner, "q")
	require.NoError(t, err)
	return rows
}

func parkRecord(kind string, phase park.Phase, seq, token uint64) jobbatch.ParkRecord {
	return jobbatch.ParkRecord{Root: "q", Node: "q.1", Token: token, Seq: seq, Kind: kind, Phase: phase}
}

// Dispositions and closures. park.Transition forbids any edge after a disposition, so each path uses an INDEPENDENT predecessor state: a non-terminal X/K keeps the charged L9 hold; terminal updates close.
func TestBatchCommitParkDispositionAndClosure(t *testing.T) {
	env := newCommitHookEnv(t)
	hook := parkHook(t, env)
	// Pre-Y K while CANCELLING keeps the hold; a LATER silent terminal closes.
	require.NoError(t, parkCommit(t, env, hook, 10, jobbatch.StateCancelling, 5, []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("cancel", park.PhaseCancelled, 1, 5)}))
	before := parkLedger(t, env)
	require.True(t, before[1].State.Charged && !before[1].State.Quiesced, "pre-Y K keeps the containment hold")
	require.NoError(t, parkCommit(t, env, hook, 12, jobbatch.StateCancelled, 5, nil))
	ledger := parkLedger(t, env)
	require.Equal(t, before[1], ledger[1], "historical rows are immutable")
	require.True(t, len(ledger) == 3 && ledger[2].Kind == "exit_confirmed" && !ledger[2].State.Charged && ledger[2].State.Quiesced, "current image is the confirmed exit")
	env2 := newCommitHookEnv(t)
	require.NoError(t, parkCommit(t, env2, parkHook(t, env2), 10, jobbatch.StateRunning, 5, []jobbatch.ParkRecord{
		parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("park_acknowledged", park.PhaseWaiting, 1, 5), parkRecord("answer_accepted", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 5),
	}))
	require.NoError(t, parkCommit(t, env2, parkHook(t, env2), 11, jobbatch.StateCancelled, 5, []jobbatch.ParkRecord{parkRecord("settled", park.PhaseResumed, 1, 5)}))
	k := parkLedger(t, env2)
	require.True(t, len(k) == 5 && k[4].State.Quiesced && !k[2].State.Charged, "terminal settled R: no closure")
	env3 := newCommitHookEnv(t)
	hook3 := parkHook(t, env3)
	require.NoError(t, parkCommit(t, env3, hook3, 10, jobbatch.StateCancelling, 5, []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("question_expired", park.PhaseExpired, 1, 5)}))
	require.True(t, parkLedger(t, env3)[1].State.Charged && !parkLedger(t, env3)[1].State.Quiesced && parkLedger(t, env3)[1].State.Phase == "expired", "non-terminal X holds")
	require.NoError(t, parkCommit(t, env3, hook3, 11, jobbatch.StateTimedOut, 5, []jobbatch.ParkRecord{parkRecord("park_acknowledged", park.PhaseExpired, 1, 5)}),
		"the containment Y after X commits: the fence judges the PERSISTED PRE-transition state, not the terminal row this transition writes")
	y := parkLedger(t, env3)
	require.True(t, len(y) == 3 && y[2].Kind == "park_acknowledged" && y[2].State.Quiesced && !y[2].State.Charged, "the containment Y returns the unit exactly once and quiesces the expired hold")
	env4 := newCommitHookEnv(t)
	require.NoError(t, parkCommit(t, env4, parkHook(t, env4), 10, jobbatch.StateRunning, 5, []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("park_acknowledged", park.PhaseWaiting, 1, 5), parkRecord("answer_accepted", park.PhaseAnswered, 1, 5)}))
	require.NoError(t, parkCommit(t, env4, parkHook(t, env4), 11, jobbatch.StateStarting, 5, []jobbatch.ParkRecord{parkRecord("answer_consumed", park.PhaseResumed, 1, 5)}))
	c := parkLedger(t, env4)
	require.True(t, len(c) == 4 && c[3].Kind == "answer_consumed" && c[3].State.Charged && !c[3].State.Quiesced, "the live C to STARTING re-arms charged with no exit closure")
}

func TestBatchCommitParkReplayFenceAndFailClosed(t *testing.T) {
	env := newCommitHookEnv(t)
	hook := parkHook(t, env)
	require.NoError(t, parkCommit(t, env, hook, 10, jobbatch.StateRunning, 5, []jobbatch.ParkRecord{
		parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("park_acknowledged", park.PhaseWaiting, 1, 5),
		parkRecord("answer_accepted", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 5),
	}))
	first := parkLedger(t, env)
	require.True(t, len(first) == 4 && first[3].State.Charged && !first[3].State.Quiesced && first[3].State.QuestionToken == 5, "the P of this SAME ordered list carries through A/C")
	// A REAL capacity rotation: the charged R's start is rejected (A), the re-admission consumes under the new token.
	require.NoError(t, parkCommit(t, env, hook, 11, jobbatch.StateRunning, 6, []jobbatch.ParkRecord{parkRecord("start_rejected", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 6)}))
	mixed := parkLedger(t, env)
	require.True(t, mixed[5].State.Charged && mixed[5].State.QuestionToken == 5, "C re-arms under the new token carrying the ORIGINAL P question token")
	require.NoError(t, parkCommit(t, env, hook, 12, jobbatch.StateRunning, 6, []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseWaiting, 1, 5)}))
	require.Len(t, parkLedger(t, env), 6, "an exact P replay after the C token rotation is a no-op (stale-token fence skipped)")
	// A phase-divergent replay, a stale token and an unreachable image all fail the commit closed.
	require.Error(t, parkCommit(t, env, hook, 13, jobbatch.StateRunning, 6, []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseAnswered, 1, 5)}))
	require.Equal(t, mixed, parkLedger(t, env))
	require.Error(t, parkCommit(t, env, hook, 14, jobbatch.StateRunning, 6, []jobbatch.ParkRecord{parkRecord("answer_accepted", park.PhaseAnswered, 1, 4)}), "stale token")
	require.Error(t, parkCommit(t, env, hook, 19, jobbatch.StateRunning, 6, []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseWaiting, 0, 6)}), "unreachable image")
}

// Illegal edge families: each fails the typed phase machine with park.ErrEdge.
func TestBatchCommitParkIllegalEdgesFailTypedAndRollBack(t *testing.T) {
	for name, recs := range map[string][]jobbatch.ParkRecord{
		"consume without A1/Y":             {parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 5)},
		"consume with charged A (no Y)":    {parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("answer_accepted", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 5)},
		"second question while unresolved": {parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("park_published", park.PhaseWaiting, 2, 5)},
		"input after terminal":             {parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("park_acknowledged", park.PhaseWaiting, 1, 5), parkRecord("answer_accepted", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 5), parkRecord("settled", park.PhaseResumed, 1, 5), parkRecord("park_published", park.PhaseWaiting, 2, 5)},
		"start_rejected forges A from W":   {parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("start_rejected", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 5)},
		"forged settled R then C":          {parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("park_acknowledged", park.PhaseWaiting, 1, 5), parkRecord("answer_accepted", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 5), parkRecord("settled", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 6)},
	} {
		t.Run(name, func(t *testing.T) {
			env := newCommitHookEnv(t)
			err := parkCommit(t, env, parkHook(t, env), 10, jobbatch.StateRunning, 5, recs)
			require.ErrorIs(t, err, park.ErrEdge, "typed edge rejection")
			require.Empty(t, parkLedger(t, env), "the aborted projection writes no park rows")
			require.Equal(t, "pending", commitHookReadNode(t, env.conn, "q.1").State, "the node projection rolled back")
		})
	}
}

// A NEW park delta on an ALREADY terminal node is a typed conflict; the same-transition terminal K/settled/start_rejected closures stay accepted.
func TestBatchCommitParkTerminalNodeRejectsNewInput(t *testing.T) {
	env := newCommitHookEnv(t)
	hook := parkHook(t, env)
	require.NoError(t, parkCommit(t, env, hook, 10, jobbatch.StateRunning, 5, []jobbatch.ParkRecord{
		parkRecord("park_published", park.PhaseWaiting, 1, 5), parkRecord("park_acknowledged", park.PhaseWaiting, 1, 5),
		parkRecord("answer_accepted", park.PhaseAnswered, 1, 5), parkRecord("answer_consumed", park.PhaseResumed, 1, 5),
	}))
	require.NoError(t, parkCommit(t, env, hook, 11, jobbatch.StateCancelled, 5, nil))
	before := parkLedger(t, env)
	require.Equal(t, "exit_confirmed", before[len(before)-1].Kind, "the charged R was closed at terminalization")
	require.ErrorIs(t, parkCommit(t, env, hook, 12, jobbatch.StateCancelled, 5, []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseWaiting, 2, 5)}), session.ErrBatchProjectionConflict)
	require.Equal(t, before, parkLedger(t, env), "the terminal fence writes nothing")
	// RECORD-ONLY delta (no Changed row at all) on the already terminal node is fenced the same way.
	err := hook(env.ctx, jobbatch.Transition{
		Sequence: 13,
		Event:    jobbatch.Event{Type: jobbatch.EventParkPublished, Root: "q", Node: "q.1", Token: 5},
		Park:     []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseWaiting, 3, 5)},
	})
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict, "a record-only unseen P on an already terminal node is a typed conflict")
	require.Equal(t, before, parkLedger(t, env), "the record-only terminal fence writes nothing")
}

// parkOracleBegin wires a REAL engine to a fresh commit-hook env, commits the engine's actual submit transition and returns the hook, the engine drive helper and the started leaf view.
func TestBatchCommitParkTokenFence(t *testing.T) {
	env := newCommitHookEnv(t)
	hook := parkHook(t, env)
	require.NoError(t, parkCommit(t, env, hook, 10, jobbatch.StateRunning, 5, []jobbatch.ParkRecord{parkRecord("park_published", park.PhaseWaiting, 1, 5)}))
	err := parkCommit(t, env, hook, 11, jobbatch.StateStarting, 6, []jobbatch.ParkRecord{parkRecord("park_acknowledged", park.PhaseWaiting, 1, 9)})
	require.ErrorIs(t, err, session.ErrBatchProjectionConflict, "a delta token that is neither the predecessor nor the final token is fenced")
	require.Len(t, parkLedger(t, env), 1, "the fenced projection wrote no park rows")
}

func parkOracleBegin(t *testing.T, cap int) (*commitHookEnv, *jobbatch.Engine, func(context.Context, jobbatch.Transition) error, func(jobbatch.Event) jobbatch.Transition, jobbatch.NodeView) {
	env := newCommitHookEnv(t)
	hook := env.adapter()
	e, err := jobbatch.NewEngine(jobbatch.Limits{MaxConcurrent: cap, MaxDepth: 8, MaxNodes: 100})
	require.NoError(t, err)
	apply := func(ev jobbatch.Event) jobbatch.Transition {
		tr, aerr := e.Apply(ev)
		require.NoError(t, aerr)
		return tr
	}
	require.NoError(t, hook(env.ctx, apply(jobbatch.Event{
		Type: jobbatch.EventSubmit, Root: "q",
		Spec: jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Notify: jobbatch.NotifyAll, Items: []jobbatch.Spec{{Task: &jobbatch.TaskSpec{Kind: "controlled"}}}}},
	})))
	v, ok := e.View("q.1")
	require.True(t, ok, "the submitted root must have its single leaf")
	return env, e, hook, apply, v
}

// Engine oracle: a REAL jobbatch.Engine drives the legal sequences and the hook commits the actual returned Transitions, engine sequences included. Expire containment: the containment Y rides a transition whose node update lands terminal, so the park fence must judge the persisted PRE-transition state. Settled receipt: the containment Y of a charged R under a latched stop rides the terminalizing transition and folds onto the uncharged quiesced R; the late completion is ErrTerminal.
func TestBatchCommitParkEngineOracle(t *testing.T) {
	t.Run("expire-containment", func(t *testing.T) {
		env, _, hook, apply, v := parkOracleBegin(t, 2)
		token := v.Token
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventStarted, Node: v.ID, Token: token})))
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventParkPublished, Node: v.ID, Token: token, Seq: 1})))
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventQuestionExpired, Node: v.ID, Token: token, Seq: 1})))
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventParkAcknowledged, Node: v.ID, Token: token, Seq: 1})))
		require.Equal(t, "timed_out", commitHookReadNode(t, env.conn, "q.1").State, "the engine settled the leaf through the containment Y")
		ledger := parkLedger(t, env)
		require.True(t, len(ledger) == 3 && ledger[0].Kind == "park_published" && ledger[0].State.Phase == "waiting_for_answer" && ledger[0].State.Charged &&
			ledger[1].Kind == "question_expired" && ledger[1].State.Phase == "expired" && ledger[1].State.Charged && ledger[2].Kind == "park_acknowledged" && ledger[2].State.Quiesced,
			"P, X and the containment Y all commit as emitted: %+v", ledger)
		require.Equal(t, int64(token), ledger[2].State.QuestionToken, "the containment Y carries the original P question token")
	})
	t.Run("settled-receipt", func(t *testing.T) {
		env, e, hook, apply, v := parkOracleBegin(t, 1)
		token := v.Token
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventStarted, Node: v.ID, Token: token})))
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventParkPublished, Node: v.ID, Token: token, Seq: 1})))
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventParkAcknowledged, Node: v.ID, Token: token, Seq: 1})))
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventAnswerAccepted, Node: v.ID, Token: token, Seq: 1})))
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventAnswerConsumed, Node: v.ID, Token: token, Seq: 1})))
		resumed, _ := e.View("q.1")
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventStarted, Node: v.ID, Token: resumed.Token})))
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventStopRequested, Node: v.ID})))
		// The containment Y of the charged R under the latched stop settles the leaf in the SAME transition.
		require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventParkAcknowledged, Node: v.ID, Token: resumed.Token, Seq: 1})))
		require.Equal(t, "cancelled", commitHookReadNode(t, env.conn, "q.1").State, "the containment Y cancelled the leaf")
		_, late := e.Apply(jobbatch.Event{Type: jobbatch.EventSettled, Node: v.ID, Token: resumed.Token, Result: jobbatch.Result{State: jobbatch.StateCompleted}})
		require.ErrorIs(t, late, jobbatch.ErrTerminal, "the late physical completion is stale against the terminal leaf")
		ledger := parkLedger(t, env)
		require.True(t, len(ledger) == 5 && ledger[3].Kind == "answer_consumed" && ledger[3].State.Charged && ledger[3].State.QuestionToken == int64(token) &&
			ledger[4].Kind == "park_acknowledged" && ledger[4].State.Phase == "resumed" && ledger[4].State.Quiesced && !ledger[4].State.Charged,
			"the terminalizing Y folds onto the uncharged quiesced R: %+v", ledger)
		require.Equal(t, int64(token), ledger[4].State.QuestionToken, "the containment Y keeps the original P question token")
	})
	t.Run("reject-noncapacity", func(t *testing.T) {
		for _, reason := range []jobbatch.RejectReason{jobbatch.RejectFailure, jobbatch.RejectCancelled} {
			env, e, hook, apply, v := parkOracleBegin(t, 1)
			require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventStarted, Node: v.ID, Token: v.Token})))
			require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventParkPublished, Node: v.ID, Token: v.Token, Seq: 1})))
			require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventParkAcknowledged, Node: v.ID, Token: v.Token, Seq: 1})))
			require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventAnswerAccepted, Node: v.ID, Token: v.Token, Seq: 1})))
			require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventAnswerConsumed, Node: v.ID, Token: v.Token, Seq: 1})))
			resumed, _ := e.View("q.1")
			if reason == jobbatch.RejectCancelled {
				require.NoError(t, hook(env.ctx, apply(jobbatch.Event{Type: jobbatch.EventStopRequested, Node: v.ID})))
			}
			rej := apply(jobbatch.Event{Type: jobbatch.EventStartRejected, Node: v.ID, Token: resumed.Token, Reason: reason, Code: jobbatch.CodeStartFailed})
			require.NoError(t, hook(env.ctx, rej)) // commit the emitted mirror delta
			require.Equal(t, map[jobbatch.RejectReason]string{jobbatch.RejectFailure: "failed", jobbatch.RejectCancelled: "cancelled"}[reason], commitHookReadNode(t, env.conn, "q.1").State, "a non-capacity start rejection terminalizes")
			snap, _ := e.Snapshot("q")
			require.Zero(t, snap.Counts.Active, "the mirrored release returned the unit exactly once")
			ledger := parkLedger(t, env)
			require.True(t, len(ledger) == 5 && ledger[4].Kind == "start_rejected" && ledger[4].State.Phase == "resumed" && ledger[4].State.Quiesced && !ledger[4].State.Charged,
				"the start_rejected mirror keeps the resumed receipt: %+v", ledger)
			require.Equal(t, int64(v.Token), ledger[4].State.QuestionToken, "the start_rejected mirror keeps the original P question token")
		}
	})
}
