package jobbatch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/park"
	"github.com/stretchr/testify/require"
)

func runtimeTestCommitNew(t *testing.T, hook func(context.Context, Transition) error) (*Runner, *runtimeTestExecutor, *runtimeTestClock, context.Context) {
	t.Helper()
	ctx := runtimeTestContext(t)
	e := &runtimeTestExecutor{starts: make(chan *runtimeTestAttempt, 32)}
	c := &runtimeTestClock{armed: make(chan *runtimeTestTimer, 128)}
	r, err := newRunnerWithClock(context.Background(), RunnerConfig{Limits: Limits{MaxConcurrent: 2, MaxDepth: 16, MaxNodes: 128}, Executor: e, ControlTimeout: 50 * time.Second, RecordRetention: 128, CommitHook: hook, CommitTimeout: time.Second}, c)
	require.NoError(t, err)
	return r, e, c, ctx
}

func TestRuntimeCommitSubmitBarrier(t *testing.T) {
	t.Parallel()
	entered := make(chan Transition, 8)
	release := make(chan struct{})
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		entered <- tr
		if tr.Event.Type == EventSubmit {
			<-release
		}
		return nil
	})
	reply := make(chan *Batch, 1)
	go func() {
		b, _ := r.Submit(ctx, SubmitRequest{Root: "r", Spec: OneItem(TaskSpec{Kind: "test"})})
		reply <- b
	}()
	runtimeTestReceive(t, ctx, entered)
	r.feed.mu.Lock()
	head := r.feed.head
	r.feed.mu.Unlock()
	require.Zero(t, head, "feed published before commit")
	select {
	case <-e.starts:
		t.Fatal("Start dispatched before commit")
	default:
	}
	select {
	case <-reply:
		t.Fatal("reply before commit")
	default:
	}
	close(release)
	b := runtimeTestReceive(t, ctx, reply)
	require.NotNil(t, b)
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	runtimeTestFinish(t, ctx, r, a, StateCompleted)
	runtimeTestWait(t, ctx, b)
	runtimeTestClose(t, ctx, r)
}

func TestRuntimeCommitFailure(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"error", "panic", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			held := make(chan struct{})
			entered := make(chan struct{}, 1)
			calls := make(chan EventType, 32)
			r, e, c, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
				calls <- tr.Event.Type
				if tr.Event.Type != EventSettled {
					return nil
				}
				entered <- struct{}{}
				switch mode {
				case "panic":
					panic("private")
				case "timeout":
					<-held
				}
				return errors.New("private")
			})
			b := runtimeTestSubmit(t, ctx, r, "r", OneItem(TaskSpec{Kind: "test"}))
			a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			before := runtimeTestPage(t, ctx, r)
			a.report(Result{State: StateCompleted})
			runtimeTestReceive(t, ctx, entered)
			if mode == "timeout" {
				// Submit, Started and Settled have each armed a commit timer.
				for range 3 {
					runtimeTestReceive(t, ctx, c.armed)
				}
				c.advance(time.Second)
			}
			runtimeTestReceive(t, ctx, r.Faulted())
			require.ErrorIs(t, r.FaultErr(), ErrCommitFailed)
			select {
			case <-b.Done():
				t.Fatal("uncommitted Done closed")
			default:
			}
			_, err := b.Wait(ctx)
			require.ErrorIs(t, err, ErrCommitFailed)
			page, err := r.Events(ctx, 1)
			require.NoError(t, err)
			require.Equal(t, before.Head, page.Head, "failed transition published")
			require.Zero(t, page.Final)
			_, err = r.Events(ctx, page.Next)
			require.ErrorIs(t, err, ErrCommitFailed)
			require.ErrorIs(t, r.Close(ctx), ErrCommitFailed, "fault Close must not succeed")
			require.ErrorIs(t, r.CapacityAvailable(ctx, ""), ErrCommitFailed)
			require.ErrorIs(t, r.Stop(ctx, "r"), ErrCommitFailed)
			require.ErrorIs(t, r.Release(ctx, "r"), ErrCommitFailed)
			_, err = r.View(ctx, "r")
			require.ErrorIs(t, err, ErrCommitFailed)
			_, err = r.Snapshot(ctx, "r")
			require.ErrorIs(t, err, ErrCommitFailed)
			_, err = r.Output(ctx, "r.1", 0)
			require.ErrorIs(t, err, ErrCommitFailed)
			require.ErrorIs(t, r.Inject(ctx, "r.1", nil), ErrCommitFailed)
			_, err = r.Add(ctx, AddRequest{Parent: "r", Items: []Spec{runtimeTestTask()}})
			require.ErrorIs(t, err, ErrCommitFailed)
			_, err = r.Submit(ctx, SubmitRequest{})
			require.ErrorIs(t, err, ErrCommitFailed)
			require.Len(t, calls, 3, "hook invoked after fault")
			close(held)
		})
	}
}

func TestRuntimeCommitHeldContainment(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventAdd {
			entered <- struct{}{}
			<-release
		}
		return nil
	})
	b := runtimeTestSubmit(t, ctx, r, "r", OneItem(TaskSpec{Kind: "test"}))
	stopped := make(chan struct{}, 2)
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{stop: func(context.Context) error { stopped <- struct{}{}; return nil }})
	added := make(chan error, 1)
	go func() { _, err := r.Add(ctx, AddRequest{Parent: "r", Items: []Spec{runtimeTestTask()}}); added <- err }()
	runtimeTestReceive(t, ctx, entered)
	stopReply := make(chan error, 1)
	go func() { stopReply <- r.Stop(ctx, "r") }()
	runtimeTestReceive(t, ctx, stopped)
	select {
	case <-e.starts:
		t.Fatal("Add Start before commit")
	default:
	}
	select {
	case <-stopReply:
		t.Fatal("Stop reply before commit")
	default:
	}
	close(release)
	require.NoError(t, runtimeTestReceive(t, ctx, added))
	require.NoError(t, runtimeTestReceive(t, ctx, stopReply))
	// Add's committed Start can be in flight when Stop is accepted.
	select {
	case next := <-e.starts:
		require.Error(t, next.ctx.Err())
		next.decision <- runtimeTestDecision{err: errors.New("cancelled")}
	default:
	}
	a.report(Result{State: StateCancelled})
	runtimeTestWait(t, ctx, b)
	runtimeTestClose(t, ctx, r)
}

func TestRuntimeCommitInFlightFault(t *testing.T) {
	t.Parallel()
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventCapacityAvailable {
			return ErrCommitFailed
		}
		return nil
	})
	b := runtimeTestSubmit(t, ctx, r, "r", OneItem(TaskSpec{Kind: "test"}))
	a := runtimeTestReceive(t, ctx, e.starts)
	require.ErrorIs(t, r.CapacityAvailable(ctx, ""), ErrCommitFailed, "failed request got normal reply")
	runtimeTestReceive(t, ctx, r.Faulted())
	runtimeTestReceive(t, ctx, a.ctx.Done())
	stopped := make(chan struct{}, 2)
	disposed := make(chan struct{}, 1)
	a.decision <- runtimeTestDecision{execution: &runtimeTestExecution{stop: func(context.Context) error {
		stopped <- struct{}{}
		a.report(Result{State: StateCancelled})
		return nil
	}, dispose: func(context.Context) error { disposed <- struct{}{}; return nil }}}
	runtimeTestReceive(t, ctx, stopped)
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
	runtimeTestReceive(t, ctx, disposed)
	require.Empty(t, stopped, "containment Stop repeated")
	select {
	case <-b.Done():
		t.Fatal("uncommitted Done closed")
	default:
	}
}

func TestRuntimeCommitPublishedSummarySurvives(t *testing.T) {
	t.Parallel()
	r, _, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventHostClosing {
			return ErrCommitFailed
		}
		return nil
	})
	b := runtimeTestSubmit(t, ctx, r, "r", runtimeTestBatch(ModeParallel, NotifyAll))
	summary := runtimeTestWait(t, ctx, b)
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
	require.Equal(t, summary, runtimeTestWait(t, ctx, b))
	page := runtimeTestPage(t, ctx, r)
	require.Zero(t, page.Final)
	for _, rec := range page.Records {
		require.NotEqual(t, RecordHostClosing, rec.Type)
		require.NotEqual(t, RecordClosed, rec.Type)
	}
}

func TestRuntimeCommitTimeoutValidation(t *testing.T) {
	t.Parallel()
	cfg := RunnerConfig{Limits: Limits{MaxConcurrent: 1, MaxDepth: 2, MaxNodes: 8}, Executor: &runtimeTestExecutor{}, ControlTimeout: time.Second, RecordRetention: 8, CommitHook: func(context.Context, Transition) error { return nil }}
	for _, timeout := range []time.Duration{0, -time.Second} {
		cfg.CommitTimeout = timeout
		_, err := NewRunner(context.Background(), cfg)
		require.ErrorIs(t, err, ErrInvalidSpec)
	}
}

// RC-G3: Batch.Done must close only after the accepted terminal (Settled)
// event has been committed and published to the runner feed. While the Settled
// commit is held in the hook, Done is still open and the public Events feed
// contains no settled/notice rows. Once published, Done closes, and the feed
// for this plain run shows exactly the expected records — no extra rows or
// events — with Final (the checkpoint) set only by Close.
//
// The runner feed is the durable-publication seam available to this same-
// package harness; it does not provide or verify an actual SQL durable
// projection. This package has no "plan"/"annotation" feature; "unannotated"
// here means a default Runner run whose commit hook annotates nothing
// (returns nil, adds no records). If a literal annotated-plan concept was
// intended, it is not representable with the existing seams.
func TestRuntimeCommitDoneAwaitsDurableTerminalPublication(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventSettled {
			entered <- struct{}{}
			<-release
		}
		return nil
	})
	b := runtimeTestSubmit(t, ctx, r, "r", OneItem(TaskSpec{Kind: "test"}))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	a.report(Result{State: StateCompleted})
	runtimeTestReceive(t, ctx, entered) // settled accepted, commit not yet durable
	select {
	case <-b.Done():
		t.Fatal("Done closed before durable terminal publication")
	default:
	}
	page := runtimeTestPage(t, ctx, r)
	require.Zero(t, page.Final, "checkpoint before Close")
	for _, rec := range page.Records {
		require.NotEqual(t, RecordSettled, rec.Type, "settled published before commit")
		require.NotEqual(t, RecordNotice, rec.Type, "notice published before commit")
	}
	close(release)
	select {
	case <-b.Done():
	case <-ctx.Done():
		t.Fatalf("waiting for Batch.Done after terminal publication: %v", ctx.Err())
	}
	summary := b.summary
	require.Equal(t, StateCompleted, summary.State)
	require.Equal(t, summary, runtimeTestWait(t, ctx, b))
	page = runtimeTestPage(t, ctx, r)
	require.Zero(t, page.Final, "checkpoint before Close")
	types := make([]RecordType, 0, len(page.Records))
	for _, rec := range page.Records {
		types = append(types, rec.Type)
	}
	// OneItem notifies at the root only (NotifyAll): one root notice, none for the leaf.
	require.Equal(t, []RecordType{RecordSubmit, RecordCommand, RecordStarted, RecordSettled, RecordNotice}, types, "unexpected runner feed rows/events")
	require.Equal(t, uint64(len(types)), page.Head, "feed head must cover exactly the published rows")
	require.NoError(t, r.Close(ctx))
	page = runtimeTestPage(t, ctx, r)
	require.NotZero(t, page.Final, "checkpoint after Close")
	require.Equal(t, page.Head, page.Final)
	require.Equal(t, RecordClosed, page.Records[len(page.Records)-1].Type)
}

// TestRuntimeCommitEmptyAddedBatchesPublishOnlyTheirNoticeRows exercises the
// engine's empty-structure notices through the Runner's commit/publication
// seam. The CommitHook records accepted transitions; the public feed must
// contain precisely their projected rows, with no rows for an unannotated
// plan (the Runner has no plan annotation seam).
func TestRuntimeCommitEmptyAddedBatchesPublishOnlyTheirNoticeRows(t *testing.T) {
	t.Parallel()
	var committed []Transition
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		committed = append(committed, tr)
		return nil
	})
	b := runtimeTestSubmit(t, ctx, r, "R", runtimeTestBatch(ModeParallel, NotifyEach, runtimeTestTask()))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	ids, err := r.Add(ctx, AddRequest{Parent: "R", Items: []Spec{
		runtimeTestBatch(ModeParallel, NotifyEach),
		runtimeTestBatch(ModeParallel, NotifyEach),
	}})
	require.NoError(t, err)
	require.Equal(t, []ID{"R.2", "R.3"}, ids)
	for _, id := range ids {
		v := runtimeTestView(t, ctx, r, id)
		require.Equal(t, StateCompleted, v.State)
		require.Equal(t, KindBatch, v.Kind)
	}
	runtimeTestFinish(t, ctx, r, a, StateCompleted)
	summary := runtimeTestWait(t, ctx, b)
	require.Equal(t, StateCompleted, summary.State)
	select {
	case <-b.Done():
	default:
		t.Fatal("root Done remained open after terminal publication")
	}
	page := runtimeTestPage(t, ctx, r)
	wantTypes := []RecordType{RecordSubmit, RecordCommand, RecordStarted, RecordAdd, RecordNotice, RecordNotice, RecordSettled, RecordNotice, RecordNotice}
	gotTypes := make([]RecordType, 0, len(page.Records))
	for i, rec := range page.Records {
		gotTypes = append(gotTypes, rec.Type)
		require.Equal(t, uint64(i+1), rec.Cursor, "non-contiguous feed cursor")
	}
	require.Equal(t, wantTypes, gotTypes, "unannotated runner feed has extra/missing durable rows")
	require.Equal(t, uint64(len(wantTypes)), page.Head)
	require.Equal(t, uint64(len(wantTypes)+1), page.Next)
	require.Equal(t, []ID{"R.2", "R.3", "R.1", "R"}, runtimeTestNotices(page))
	var add *Transition
	var selected []ID
	for i := range committed {
		tr := &committed[i]
		if tr.Event.Type == EventAdd {
			add = tr
		}
		for _, notice := range tr.Notices {
			selected = append(selected, notice.Node)
		}
	}
	require.NotNil(t, add)
	require.Equal(t, uint64(3), add.Sequence)
	require.Equal(t, []ID{"R.2", "R.3"}, []ID{add.Notices[0].Node, add.Notices[1].Node})
	require.Equal(t, []ID{"R.2", "R.3", "R.1", "R"}, selected)
	for i, rec := range page.Records {
		if rec.Type == RecordNotice {
			require.Equal(t, rec.Sequence, page.Records[i-1].Sequence, "notice row must project its source transition")
		}
	}
	require.NoError(t, r.Close(ctx))
}

func TestRuntimeCommitSettledLeavesSkipEngineCheckpoints(t *testing.T) {
	t.Parallel()
	ctx := runtimeTestContext(t)
	executor := &runtimeTestExecutor{starts: make(chan *runtimeTestAttempt, 128)}
	var committedSettles atomic.Int64
	r, err := NewRunner(context.Background(), RunnerConfig{
		Limits: Limits{MaxConcurrent: 65, MaxDepth: 8, MaxNodes: 128}, Executor: executor,
		ControlTimeout: time.Second, RecordRetention: 512, CommitTimeout: time.Second,
		CommitHook: func(_ context.Context, tr Transition) error {
			if tr.Event.Type == EventSettled {
				committedSettles.Add(1)
			}
			return nil
		},
	})
	require.NoError(t, err)
	defer runtimeTestClose(t, ctx, r)
	checkpointCalls := atomic.Int64{}
	r.engine.checkpointProbe = func() { checkpointCalls.Add(1) }
	var rootAttempt *runtimeTestAttempt

	b := runtimeTestSubmit(t, ctx, r, "settledfast", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
	ids, err := r.Add(ctx, AddRequest{Parent: "settledfast", Items: func() []Spec {
		items := make([]Spec, 64)
		for i := range items {
			items[i] = runtimeTestTask()
		}
		return items
	}()})
	require.NoError(t, err)
	require.Len(t, ids, 64)
	checkpointCallsAfterAdd := checkpointCalls.Load()
	require.EqualValues(t, 1, checkpointCallsAfterAdd, "Add must retain its checkpoint")

	attempts := make([]*runtimeTestAttempt, 0, 65)
	for range 65 {
		attempts = append(attempts, runtimeTestAccept(t, ctx, r, executor, &runtimeTestExecution{}))
	}
	settled := 0
	for _, a := range attempts {
		if a.launch.ID == "settledfast.1" {
			continue // Keep the original root child active; measure only the 64 added leaves.
		}
		a.report(Result{State: StateCompleted})
		settled++
	}
	for _, a := range attempts {
		if a.launch.ID != "settledfast.1" {
			runtimeTestRecordToken(t, ctx, r, RecordSettled, a.launch.ID, a.launch.Token)
		}
	}
	require.Equal(t, 64, settled)
	require.EqualValues(t, 64, committedSettles.Load())
	if got := checkpointCalls.Load(); got != checkpointCallsAfterAdd {
		t.Fatalf("ordinary Settled events checkpointed: got %d, want %d", got, checkpointCallsAfterAdd)
	}
	if got := committedSettles.Load(); got != int64(settled) {
		t.Fatalf("expected %d committed Settled events, got %d", settled, got)
	}
	for _, a := range attempts {
		if a.launch.ID == "settledfast.1" {
			rootAttempt = a
			break
		}
	}
	require.NotNil(t, rootAttempt)
	rootAttempt.report(Result{State: StateCompleted})
	runtimeTestRecordToken(t, ctx, r, RecordSettled, rootAttempt.launch.ID, rootAttempt.launch.Token)
	runtimeTestWait(t, ctx, b)
}

func TestRuntimeCommitParkedSiblingSettledCheckpointsAndRestores(t *testing.T) {
	t.Parallel()
	checkpointCalls := atomic.Int64{}
	runtimeParkFaultRollback(t, EventSettled, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
		r, e, ctx := s.r, s.e, s.ctx
		runtimeTestSubmit(t, ctx, r, "parked-sibling", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
		parked := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		sibling := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		v := runtimeTestView(t, ctx, r, parked.launch.ID)
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: v.ID, Token: v.Token, Seq: 1}))
		runtimeParkFaultRetireDriver(t, s, parked, v.Token)
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: v.ID, Token: v.Token, Seq: 1}))
		r.engine.checkpointProbe = func() { checkpointCalls.Add(1) }
		return v.ID, func() { sibling.report(Result{State: StateCompleted}) }
	})
	require.EqualValues(t, 1, checkpointCalls.Load(), "Settled with a parked sibling must checkpoint")
}

type runtimeParkCommitRollbackState struct {
	engine             runtimeParkRollbackState
	liveParkStates     int
	pendingResumeCount int
}

func runtimeParkCommitSnapshot(e *Engine) runtimeParkCommitRollbackState {
	return runtimeParkCommitRollbackState{
		engine: runtimeParkSnapshot(e), liveParkStates: e.liveParkStates,
		pendingResumeCount: e.pendingResumeCount,
	}
}

func TestRuntimeCommitChargedDispositionSettledFaultRestores(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		ownLeaf bool
	}{
		{name: "sibling-physical-settled"},
		{name: "held-leaf-settled", ownLeaf: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var checkpointCalls, failedSettles atomic.Int64
			var faultNode ID
			r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
				if tr.Event.Type == EventSettled && tr.Event.Node == faultNode {
					failedSettles.Add(1)
					return ErrCommitFailed
				}
				return nil
			})
			t.Cleanup(func() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = r.Close(closeCtx)
			})

			runtimeTestSubmit(t, ctx, r, "charged-disposition", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			first := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			second := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			held, sibling := first, second
			if held.launch.ID == "charged-disposition.2" {
				held, sibling = second, first
			}
			if tc.ownLeaf {
				faultNode = held.launch.ID
			} else {
				faultNode = sibling.launch.ID
			}
			heldView := runtimeTestView(t, ctx, r, held.launch.ID)
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: held.launch.ID, Token: heldView.Token, Seq: 1}))
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventQuestionExpired, Node: held.launch.ID, Token: heldView.Token, Seq: 1}))
			attempt := r.engine.nodes[held.launch.ID].park
			require.Equal(t, park.PhaseExpired, attempt.Phase)
			require.True(t, attempt.Charged, "expire-before-ack must retain the held unit")
			// Order the snapshot after expiry containment's committed Stop report.
			runtimeTestRecordToken(t, ctx, r, RecordControl, held.launch.ID, held.launch.Token)

			faultNode = sibling.launch.ID
			if tc.ownLeaf {
				faultNode = held.launch.ID
			}
			trigger := func() runtimeParkCommitRollbackState {
				// Checkpoint counts start after setup so exactly the failing Settled is measured.
				r.engine.checkpointProbe = func() { checkpointCalls.Add(1) }
				before := runtimeParkCommitSnapshot(r.engine)
				if tc.ownLeaf {
					// A physical report during charged X is stale by contract; submit this leaf's
					// own ordinary Settled through the real Runner event intake instead.
					err := r.request(ctx, &runnerRequest{event: Event{Type: EventSettled, Node: held.launch.ID, Token: held.launch.Token, Result: Result{State: StateCompleted}}}).err
					require.ErrorIs(t, err, ErrCommitFailed)
				} else {
					sibling.report(Result{State: StateCompleted})
				}
				runtimeTestReceive(t, ctx, r.Faulted())
				require.ErrorIs(t, r.FaultErr(), ErrCommitFailed)
				require.EqualValues(t, 1, checkpointCalls.Load(), "the faulting Settled must checkpoint once")
				require.EqualValues(t, 1, failedSettles.Load(), "CommitHook must fail only the expected Settled")
				return before
			}
			before := trigger()
			e.reportAll(Result{State: StateCancelled})
			require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
			require.Equal(t, before, runtimeParkCommitSnapshot(r.engine), "failed Settled did not restore park state and both counters")
		})
	}
}

func TestRuntimeCommitOrdinarySettledFaultDoesNotLeakWithoutLivePark(t *testing.T) {
	t.Parallel()
	var checkpointCalls, failedSettles, startDispatches atomic.Int64
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventSettled && tr.Event.Node == "ordinary-settled.1" {
			failedSettles.Add(1)
			return ErrCommitFailed
		}
		return nil
	})
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.Close(closeCtx)
	})
	r.dispatchProbe = func(Launch) { startDispatches.Add(1) }
	b := runtimeTestSubmit(t, ctx, r, "ordinary-settled", runtimeTestBatch(ModeSequential, NotifyAll, runtimeTestTask(), runtimeTestTask()))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	require.Equal(t, ID("ordinary-settled.1"), a.launch.ID)
	require.EqualValues(t, 1, startDispatches.Load(), "first child must be the only initial dispatch")
	before := runtimeTestPage(t, ctx, r)
	r.engine.checkpointProbe = func() { checkpointCalls.Add(1) }
	a.report(Result{State: StateCompleted})
	runtimeTestReceive(t, ctx, r.Faulted())
	require.ErrorIs(t, r.FaultErr(), ErrCommitFailed)

	require.EqualValues(t, 0, checkpointCalls.Load(), "ordinary Settled without live park state must skip the Engine checkpoint")
	require.EqualValues(t, 1, failedSettles.Load(), "the ordinary Settled commit did not fail exactly once")
	require.Zero(t, r.engine.liveParkStates)
	require.Zero(t, r.engine.pendingResumeCount)
	select {
	case <-b.Done():
		t.Fatal("uncommitted Done closed")
	default:
	}
	_, err := b.Wait(ctx)
	require.ErrorIs(t, err, ErrCommitFailed)
	_, err = r.View(ctx, "ordinary-settled")
	require.ErrorIs(t, err, ErrCommitFailed)
	_, err = r.Snapshot(ctx, "ordinary-settled")
	require.ErrorIs(t, err, ErrCommitFailed)
	page, err := r.Events(ctx, 1)
	require.NoError(t, err, "already-published feed rows remain readable")
	require.Equal(t, before, page, "failed Settled changed the public feed")
	unpublished, err := r.Events(ctx, before.Next)
	require.ErrorIs(t, err, ErrCommitFailed)
	require.Equal(t, before.Head, unpublished.Head)
	require.Empty(t, unpublished.Records, "failed Settled published an event")
	_, err = r.Output(ctx, a.launch.ID, 0)
	require.ErrorIs(t, err, ErrCommitFailed)
	require.ErrorIs(t, r.Inject(ctx, a.launch.ID, nil), ErrCommitFailed)
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
	require.EqualValues(t, 1, startDispatches.Load(), "failed Settled dispatched another Start")
	require.Empty(t, e.starts, "failed Settled left a speculative Start queued")

	// A successful ordinary Settled in the equivalent batch must dispatch its successor.
	controlDispatches := atomic.Int64{}
	controlRunner, controlExecutor, _, controlCtx := runtimeTestCommitNew(t, func(context.Context, Transition) error { return nil })
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = controlRunner.Close(closeCtx)
	})
	controlRunner.dispatchProbe = func(Launch) { controlDispatches.Add(1) }
	controlBatch := runtimeTestSubmit(t, controlCtx, controlRunner, "ordinary-control", runtimeTestBatch(ModeSequential, NotifyAll, runtimeTestTask(), runtimeTestTask()))
	controlFirst := runtimeTestAccept(t, controlCtx, controlRunner, controlExecutor, &runtimeTestExecution{})
	runtimeTestFinish(t, controlCtx, controlRunner, controlFirst, StateCompleted)
	controlSecond := runtimeTestAccept(t, controlCtx, controlRunner, controlExecutor, &runtimeTestExecution{})
	require.Equal(t, ID("ordinary-control.2"), controlSecond.launch.ID)
	require.EqualValues(t, 2, controlDispatches.Load(), "successful Settled must dispatch the successor")
	runtimeTestFinish(t, controlCtx, controlRunner, controlSecond, StateCompleted)
	runtimeTestWait(t, controlCtx, controlBatch)
}

func TestEngineParkLiveStateCountTracksResumeScenario(t *testing.T) {
	e := parkTestEngine(t, 1, nil)
	aToken := parkTestLeaf(t, e, "park-count-a", "")
	coreTestApply(t, e, Event{Type: EventSubmit, Root: "park-count-b", Spec: OneItem(TaskSpec{Kind: "controlled"})})
	parkTestCheckLiveStates(t, e)

	parkTestApply(t, e, parkTestEvent(EventParkPublished, "park-count-a.1", aToken, 1))
	require.Equal(t, 1, e.liveParkStates)
	parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "park-count-a.1", aToken, 1))
	parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "park-count-a.1", aToken, 1))
	parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "park-count-a.1", aToken, 1))
	require.True(t, e.nodes["park-count-a.1"].parkResume)
	require.True(t, (&Runner{engine: e}).parkCheckpointEvent(Event{Type: EventStarted}), "a pending resume checkpoints even for an unlisted event")

	b, _ := e.View("park-count-b.1")
	parkTestApply(t, e, Event{Type: EventStarted, Node: b.ID, Token: b.Token})
	parkTestApply(t, e, Event{Type: EventSettled, Node: b.ID, Token: b.Token, Result: Result{State: StateCompleted}})
	a, _ := e.View("park-count-a.1")
	require.False(t, e.nodes[a.ID].parkResume)
	require.Equal(t, 1, e.liveParkStates, "the resumed park receipt remains counted")
	r := &Runner{engine: e}
	require.False(t, r.parkCheckpointEvent(Event{Type: EventStarted}), "a non-listed event without pending resume must skip the checkpoint")
	require.True(t, r.parkCheckpointEvent(Event{Type: EventSettled}), "a listed event with a live park state must checkpoint")
	parkTestApply(t, e, Event{Type: EventStarted, Node: a.ID, Token: a.Token})
	parkTestApply(t, e, Event{Type: EventSettled, Node: a.ID, Token: a.Token, Result: Result{State: StateCompleted}})
	parkTestApply(t, e, Event{Type: EventRelease, Root: "park-count-a"})
	require.Zero(t, e.liveParkStates, "pruning removes the terminal park receipt")
}

func TestEngineParkLiveStateCountIncludesChargedDisposition(t *testing.T) {
	e := parkTestEngine(t, 1, nil)
	token := parkTestLeaf(t, e, "park-count-charged-disposition", "")

	parkTestApply(t, e, parkTestEvent(EventParkPublished, "park-count-charged-disposition.1", token, 1))
	parkTestApply(t, e, parkTestEvent(EventQuestionExpired, "park-count-charged-disposition.1", token, 1))
	attempt := e.nodes["park-count-charged-disposition.1"].park
	require.Equal(t, park.PhaseExpired, attempt.Phase)
	require.True(t, attempt.Charged)
	require.Greater(t, e.liveParkStates, 0, "charged disposition remains live until containment ack")
	parkTestCheckLiveStates(t, e)

	parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "park-count-charged-disposition.1", token, 1))
	require.Zero(t, e.liveParkStates, "containment ack settles the expired task")
	parkTestCheckLiveStates(t, e)
}

func TestRuntimeCommitFailedParkTransitionRestoresLiveStateCount(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventParkPublished {
			entered <- struct{}{}
			<-release
			return ErrCommitFailed
		}
		return nil
	}, nil)
	t.Cleanup(func() {
		unblock()
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.Close(closeCtx)
	})
	runtimeTestSubmit(t, ctx, r, "park-rollback-count", OneItem(TaskSpec{Kind: "controlled"}))
	runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	v := runtimeTestView(t, ctx, r, "park-rollback-count.1")
	before := runtimeParkCommitSnapshot(r.engine)
	reply := make(chan error, 1)
	go func() {
		reply <- r.parkEvent(ctx, Event{Type: EventParkPublished, Node: v.ID, Token: v.Token, Seq: 1})
	}()
	runtimeTestReceive(t, ctx, entered)
	require.Equal(t, 1, r.engine.liveParkStates, "accepted P must increment before its failed commit")
	unblock()
	require.ErrorIs(t, runtimeTestReceive(t, ctx, reply), ErrCommitFailed)
	runtimeTestReceive(t, ctx, r.Faulted())
	require.ErrorIs(t, r.FaultErr(), ErrCommitFailed)
	e.reportAll(Result{State: StateCancelled})
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
	require.Equal(t, before.liveParkStates, r.engine.liveParkStates, "failed park commit must restore live count")
	require.Equal(t, before.pendingResumeCount, r.engine.pendingResumeCount, "failed park commit must restore pending resume count")
	require.Equal(t, before.engine, runtimeParkSnapshot(r.engine), "failed park commit must restore the previous Engine state")
}
