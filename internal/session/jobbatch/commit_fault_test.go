package jobbatch

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/park"
	"github.com/stretchr/testify/require"
)

func TestCommitTimeoutCancelsBeforeFaultPublicationAndFreezesDetails(t *testing.T) {
	t.Parallel()
	entered := make(chan context.Context, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHook)
	returned := make(chan struct{}, 1)
	r, executor, clock, ctx := runtimeTestCommitHooks(t, func(ctx context.Context, _ Transition) error {
		MarkCommitPhase(ctx, CommitPhaseAcquire)
		entered <- ctx
		<-release
		MarkCommitPhase(ctx, CommitPhaseCommit)
		return nil
	}, &runnerRequestHooks{commitReturned: func() { returned <- struct{}{} }})
	t.Cleanup(func() {
		releaseHook()
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.Close(closeCtx)
	})
	reply := make(chan error, 1)
	go func() {
		_, err := r.Submit(ctx, SubmitRequest{Root: "r", Spec: OneItem(TaskSpec{Kind: "test"})})
		reply <- err
	}()
	hookContext := runtimeTestReceive(t, ctx, entered)
	runtimeTestReceive(t, ctx, clock.armed)
	timerReturned := make(chan struct{})
	// Hold fault publication so the waiting committer cannot run its deferred cancel.
	func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		go func() {
			clock.advance(time.Second)
			close(timerReturned)
		}()
		runtimeTestReceive(t, ctx, hookContext.Done())
		require.ErrorIs(t, hookContext.Err(), context.Canceled)
		select {
		case <-r.Faulted():
			t.Fatal("fault became visible before the publication barrier was released")
		default:
		}
	}()
	runtimeTestReceive(t, ctx, timerReturned)
	runtimeTestReceive(t, ctx, r.Faulted())
	var fault *CommitFault
	require.ErrorAs(t, r.FaultErr(), &fault)
	details := fault.Details()
	require.Equal(t, "timeout", details.Kind)
	require.EqualValues(t, 1, details.Sequence)
	require.Equal(t, EventSubmit, details.Event)
	require.Equal(t, time.Second, details.Budget)
	require.Equal(t, CommitPhaseAcquire, details.Phase)
	require.GreaterOrEqual(t, details.Elapsed, details.PhaseElapsed)
	require.GreaterOrEqual(t, details.PhaseElapsed, time.Duration(0))
	releaseHook()
	runtimeTestReceive(t, ctx, returned)
	require.Equal(t, details, fault.Details(), "late progress must not rewrite the first fault")
	require.ErrorIs(t, runtimeTestReceive(t, ctx, reply), ErrCommitFailed)
	page, err := r.Events(ctx, 1)
	require.ErrorIs(t, err, ErrCommitFailed)
	require.Zero(t, page.Head)
	require.Empty(t, executor.starts, "late success cannot dispatch work")
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
}

func TestCommitFaultPreservesCauseWithoutExposingContent(t *testing.T) {
	t.Parallel()
	secret := errors.New("secret-hook-payload")
	for _, kind := range []string{"error", "panic"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			r, executor, _, ctx := runtimeTestCommitHooks(t, func(ctx context.Context, _ Transition) error {
				MarkCommitPhase(ctx, CommitPhaseStatements)
				if kind == "panic" {
					panic(secret.Error())
				}
				return secret
			}, nil)
			t.Cleanup(func() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = r.Close(closeCtx)
			})
			_, err := r.Submit(ctx, SubmitRequest{Root: "r", Spec: OneItem(TaskSpec{Kind: "test"})})
			require.ErrorIs(t, err, ErrCommitFailed)
			var fault *CommitFault
			require.ErrorAs(t, err, &fault)
			require.Equal(t, kind, fault.Details().Kind)
			require.Equal(t, CommitPhaseStatements, fault.Details().Phase)
			require.Equal(t, "jobbatch: commit failed: "+kind, err.Error())
			require.NotContains(t, err.Error(), secret.Error())
			if kind == "error" {
				require.ErrorIs(t, err, secret)
			} else {
				require.NotErrorIs(t, err, secret)
			}
			require.Empty(t, executor.starts)
			require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
		})
	}
}

func TestCommitPhaseRejectsUnboundedLabelsAndIsOptional(t *testing.T) {
	t.Parallel()
	MarkCommitPhase(context.Background(), CommitPhaseCommit)
	progress := newCommitProgress()
	ctx := context.WithValue(context.Background(), commitProgressKey{}, progress)
	MarkCommitPhase(ctx, CommitPhase("secret-payload-as-phase"))
	fault := progress.fault("timeout", Transition{}, time.Second, nil)
	require.Equal(t, CommitPhaseWaitingHook, fault.Details().Phase)
	MarkCommitPhase(ctx, CommitPhasePrepare)
	require.Equal(t, CommitPhasePrepare, progress.fault("timeout", Transition{}, time.Second, nil).Details().Phase)
	require.Equal(t, CommitPhaseWaitingHook, fault.Details().Phase)
}

func TestCommitTimeoutDoesNotAdoptLateError(t *testing.T) {
	t.Parallel()
	late := errors.New("private-late-error")
	entered := make(chan struct{})
	release := make(chan struct{})
	returned := make(chan struct{}, 1)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	r, _, clock, ctx := runtimeTestCommitHooks(t, func(ctx context.Context, _ Transition) error {
		MarkCommitPhase(ctx, CommitPhasePrepare)
		close(entered)
		<-release
		MarkCommitPhase(ctx, CommitPhaseStatements)
		return late
	}, &runnerRequestHooks{commitReturned: func() { returned <- struct{}{} }})
	t.Cleanup(func() {
		unblock()
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.Close(closeCtx)
	})
	reply := make(chan error, 1)
	go func() {
		_, err := r.Submit(ctx, SubmitRequest{Root: "r", Spec: OneItem(TaskSpec{Kind: "test"})})
		reply <- err
	}()
	runtimeTestReceive(t, ctx, entered)
	runtimeTestReceive(t, ctx, clock.armed)
	clock.advance(time.Second)
	err := runtimeTestReceive(t, ctx, reply)
	var fault *CommitFault
	require.ErrorAs(t, err, &fault)
	details := fault.Details()
	unblock()
	runtimeTestReceive(t, ctx, returned)
	require.Same(t, err, r.FaultErr())
	require.Equal(t, details, fault.Details())
	require.Equal(t, "timeout", details.Kind)
	require.Equal(t, CommitPhasePrepare, details.Phase)
	require.NotErrorIs(t, err, late, "an unobserved late error is not the timeout's cause")
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
}

// TestEngineParkCommitFaultRestoresDeltas pins D2 for the PARK lane: a failed
// storage commit on a park event restores the Engine (phase, ledger, views)
// like a failed Add, and no delta leaks.
func TestEngineParkCommitFaultRestoresDeltas(t *testing.T) {
	t.Run("engine-seam-restore", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		capture := func() (uint64, map[ID]NodeView, map[ID]BatchView, *park.Attempt, int) {
			views, snaps := map[ID]NodeView{}, map[ID]BatchView{}
			for id := range e.nodes {
				v, _ := e.View(id)
				views[id] = v
				if b, ok := e.Snapshot(id); ok {
					snaps[id] = b
				}
			}
			return e.sequence, views, snaps, e.nodes["a.1"].park, e.active
		}
		seq, views, snaps, parkBefore, activeBefore := capture()
		cp := e.checkpoint()
		tr, err := e.Apply(parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		if err != nil {
			t.Fatal(err)
		}
		if len(tr.Park) != 1 || tr.Park[0].Phase != park.PhaseAnswered {
			t.Fatalf("A1 delta %+v", tr.Park)
		}
		if tr.Sequence != seq+1 {
			t.Fatalf("sequence %d", tr.Sequence)
		}
		cp.restore(e) // the storage commit failed at this cut
		gotSeq, gotViews, gotSnaps, gotPark, gotActive := capture()
		if gotSeq != seq || gotActive != activeBefore || gotPark == nil || parkBefore == nil || *gotPark != *parkBefore {
			t.Fatalf("park rollback diverged: seq %d→%d active %d→%d park %+v→%+v", seq, gotSeq, activeBefore, gotActive, *parkBefore, *gotPark)
		}
		if !reflect.DeepEqual(gotViews, views) || !reflect.DeepEqual(gotSnaps, snaps) {
			t.Fatal("failed park commit leaked public state")
		}
	})
	t.Run("runtime-fault-publishes-nothing-dispatches-nothing", func(t *testing.T) {
		reportDone := make(chan struct{}, 4)
		r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
			if tr.Event.Type == EventAnswerConsumed {
				return ErrCommitFailed
			}
			return nil
		}, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		b := runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
		a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		v := runtimeTestView(t, ctx, r, "f.1")
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
		// Retire the physical driver via a REAL stale completion (superseded by the W question): dropped, terminated.
		a.report(Result{State: StateCompleted})
		runtimeTestReceive(t, ctx, reportDone)
		h := r.attempts[v.Token].handle
		h.mu.Lock()
		terminated := h.terminated
		h.mu.Unlock()
		require.True(t, terminated, "stale W completion did not terminate the driver")
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1}))
		require.ErrorIs(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "f.1", Token: v.Token, Seq: 1}), ErrCommitFailed)
		require.ErrorIs(t, r.FaultErr(), ErrCommitFailed)
		// The rollback cleared the pending resume: no continuation start dispatches.
		require.Len(t, e.starts, 0, "continuation dispatched behind a failed commit")
		require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
		_ = b
	})
}

// parkFaultRollbackCheck simulates a storage-commit fault at the engine seam:
// capture, checkpoint, Apply ev, restore, require byte-identical state.
func parkFaultRollbackCheck(t *testing.T, e *Engine, ev Event, expectDelta bool) Transition {
	t.Helper()
	capture := func() (uint64, map[ID]NodeView, *park.Attempt, int) {
		views := map[ID]NodeView{}
		for id := range e.nodes {
			v, _ := e.View(id)
			views[id] = v
		}
		return e.sequence, views, e.nodes["a.1"].park, e.active
	}
	seq, views, att, active := capture()
	cp := e.checkpoint()
	tr, err := e.Apply(ev)
	if err != nil {
		t.Fatalf("event %+v: %v", ev, err)
	}
	if expectDelta && len(tr.Park) == 0 {
		t.Fatalf("event %+v emitted no park delta", ev)
	}
	cp.restore(e) // the storage commit failed at this cut
	gotSeq, _, gotAtt, gotActive := capture()
	// The park pointer must restore exactly, INCLUDING the both-nil case (the P baseline).
	if (gotAtt == nil) != (att == nil) || (gotAtt != nil && *gotAtt != *att) {
		t.Fatalf("rollback diverged for %+v: seq %d→%d active %d→%d park %+v→%+v", ev, seq, gotSeq, active, gotActive, att, gotAtt)
	}
	for id, v := range views {
		got, _ := e.View(id)
		if !reflect.DeepEqual(got, v) {
			t.Fatalf("rollback leaked view %s: %+v→%+v", id, v, got)
		}
	}
	return tr
}

// parkFaultDeferredC parks a.1 through P/Y/A1 and applies C while rival b.1
// holds the unit, so the admission is DEFERRED until a later event.
func parkFaultDeferredC(t *testing.T, e *Engine) (uint64, uint64) {
	t.Helper()
	a := parkTestLeaf(t, e, "a", "")
	parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", a, 1))
	parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", a, 1))
	parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", a, 1))
	b := parkTestLeaf(t, e, "b", "") // the rival wins the slot Y returned
	parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", a, 1))
	if !e.nodes["a.1"].parkResume {
		t.Fatal("C was not deferred behind the competitor")
	}
	return a, b
}

// TestEngineParkCommitFaultRollbackClasses pins D2 across EVERY park-emitting
// Apply path: park inputs, competitor Settled/CapacityAvailable admits, and
// Stop/Deadline on W/A ± pending C.
func TestEngineParkCommitFaultRollbackClasses(t *testing.T) {
	t.Run("park-inputs", func(t *testing.T) {
		// Each edge rolls back on its OWN engine with exactly its prerequisites applied
		// normally: validation fences every non-replay edge to the live attempt of the
		// current admission, so only P (first contact) is valid.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkFaultRollbackCheck(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1), true)
		// Y: needs the live P question (W, charged).
		e = parkTestEngine(t, 1, nil)
		token = parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkFaultRollbackCheck(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1), true)
		// A1: the bytes commit once, from W only.
		e = parkTestEngine(t, 1, nil)
		token = parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		parkFaultRollbackCheck(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1), true)
		// C: a pure admission REQUEST at the engine seam — applyPark only sets
		// parkResume and emits NO park delta (R rides the later parkResumeCommit).
		e = parkTestEngine(t, 1, nil)
		token = parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		parkFaultRollbackCheck(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1), false)
		// X: ONLY an unanswered WAIT expires (L8) — baseline is P alone (W, charged).
		e = parkTestEngine(t, 1, nil)
		token = parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkFaultRollbackCheck(t, e, parkTestEvent(EventQuestionExpired, "a.1", token, 1), true)
	})
	t.Run("settled-competitor-admits-deferred-c", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		_, b := parkFaultDeferredC(t, e)
		parkFaultRollbackCheck(t, e, Event{Type: EventSettled, Node: "b.1", Token: b, Result: Result{State: StateCompleted}}, true)
	})
	t.Run("capacity-available-admits-refused-claim", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1)) // slot free: admitted at C
		v2, _ := e.View("a.1")                                                   // continuation token
		parkTestApply(t, e, Event{Type: EventStartRejected, Node: "a.1", Token: v2.Token, Reason: RejectCapacity})
		parkFaultRollbackCheck(t, e, Event{Type: EventCapacityAvailable, Group: ""}, true)
	})
	t.Run("deadline-and-stop-on-wa-with-pending-c", func(t *testing.T) {
		// A deferred A is uncharged and quiesced, so EITHER cause settles the leaf directly.
		e := parkTestEngine(t, 1, nil)
		token, _ := parkFaultDeferredC(t, e)
		// Deadline on the deferred A carries the leaf's current token.
		parkFaultRollbackCheck(t, e, Event{Type: EventDeadlineExpired, Node: "a.1", Token: token}, true)
		e = parkTestEngine(t, 1, nil)
		parkFaultDeferredC(t, e)
		parkFaultRollbackCheck(t, e, Event{Type: EventStopRequested, Node: "a.1"}, true)
	})
	t.Run("stop-and-deadline-without-pending-c", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		// Deadline on the charged W latches X and arms the containment stop.
		parkFaultRollbackCheck(t, e, Event{Type: EventDeadlineExpired, Node: "a.1", Token: token}, true)
		// The X disposition accepts no further park delta: the retryable stop emits
		parkFaultRollbackCheck(t, e, Event{Type: EventStopRequested, Node: "a.1"}, false)
	})
	t.Run("release-without-park-delta-restores", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		_, b := parkFaultDeferredC(t, e)
		// EventRelease validates a TERMINAL root (an active competitor is
		// rejected ErrNotTerminal), and Release itself cannot free capacity
		// or admit the deferred C: settle the rival first so the target is
		// terminal — its Apply removes the node without a ledger decrement.
		parkTestApply(t, e, Event{Type: EventSettled, Node: "b.1", Token: b, Result: Result{State: StateCompleted}})
		parkFaultRollbackCheck(t, e, Event{Type: EventRelease, Root: "b"}, false)
		_ = b
	})
}

// parkFeedDelta returns the park DELTA feed row of a publish (only it carries
// Seq/ParkPhase); an optional kind narrows to one delta type.
func parkFeedDelta(t *testing.T, ctx context.Context, r *Runner, id ID, kind ...RecordType) Record {
	t.Helper()
	for _, rec := range runtimeTestPage(t, ctx, r).Records {
		if rec.Node == id && rec.ParkPhase != "" && (len(kind) == 0 || rec.Type == kind[0]) {
			return rec
		}
	}
	t.Fatalf("no park delta row for %s", id)
	return Record{}
}

// runtimeParkFaultScene is the live-intake scene for one REAL commit-fault rollback class.
type runtimeParkFaultScene struct {
	r           *Runner
	e           *runtimeTestExecutor
	c           *runtimeTestClock
	ctx         context.Context
	transitions chan EventType
	completions chan struct{}
	// cancelHost closes the runner's HOST context — the real owner-loop intake for EventHostClosing.
	cancelHost func()
}

// runtimeParkRollbackState captures every node's public view, park value,
// resume flag, sequence and active count (the failCommit restore surface).
type runtimeParkRollbackState struct {
	sequence uint64
	active   int
	views    map[ID]NodeView
	parks    map[ID]park.Attempt
	resumes  map[ID]bool
}

func runtimeParkSnapshot(e *Engine) runtimeParkRollbackState {
	s := runtimeParkRollbackState{
		sequence: e.sequence, active: e.active,
		views: map[ID]NodeView{}, parks: map[ID]park.Attempt{}, resumes: map[ID]bool{},
	}
	for id, n := range e.nodes {
		v, _ := e.View(id)
		s.views[id] = v
		if n.park != nil {
			s.parks[id] = *n.park
		}
		s.resumes[id] = n.parkResume
	}
	return s
}

// runtimeParkFaultRollback runs one class: drive builds a park-relevant state
// through the live intake; trigger delivers the event whose storage commit
// faults (hook fails ONLY on faultOn). The fault must surface through
// FaultErr, failCommit must restore the snapshot, no Start may dispatch.
func runtimeParkFaultRollback(t *testing.T, faultOn EventType, drive func(t *testing.T, s *runtimeParkFaultScene) (ID, func())) {
	t.Helper()
	runtimeParkFaultRollbackHost(t, faultOn, drive)
}

// runtimeParkFaultRollbackHost is runtimeParkFaultRollback on a CANCELLABLE
// HOST context: EventHostClosing triggers via s.cancelHost (the helper's base
// context is Background, which cannot fire hostDone).
func runtimeParkFaultRollbackHost(t *testing.T, faultOn EventType, drive func(t *testing.T, s *runtimeParkFaultScene) (ID, func())) {
	t.Helper()
	host, cancelHost := context.WithCancel(context.Background())
	t.Cleanup(cancelHost)
	s := &runtimeParkFaultScene{transitions: make(chan EventType, 128), completions: make(chan struct{}, 16), cancelHost: cancelHost}
	ctx := runtimeTestContext(t)
	e := &runtimeTestExecutor{starts: make(chan *runtimeTestAttempt, 32)}
	c := &runtimeTestClock{armed: make(chan *runtimeTestTimer, 128)}
	hooks := &runnerRequestHooks{
		transitioned: func(tr Transition) { s.transitions <- tr.Event.Type },
		afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				s.completions <- struct{}{}
			}
		},
	}
	r, err := newRunnerWithClockAndHooks(host, RunnerConfig{Limits: Limits{MaxConcurrent: 2, MaxDepth: 16, MaxNodes: 128}, Executor: e, ControlTimeout: 50 * time.Second, RecordRetention: 128, CommitHook: func(_ context.Context, tr Transition) error {
		if tr.Event.Type == faultOn {
			return ErrCommitFailed
		}
		return nil
	}, CommitTimeout: time.Second}, c, hooks)
	require.NoError(t, err)
	s.r, s.e, s.c, s.ctx = r, e, c, ctx
	_, trigger := drive(t, s)
	// drive is synchronous: every setup transition is delivered when it returns
	// (transitioned fires at applyDurable); drain them so the next receive reads the FAULTED one.
drain:
	for {
		select {
		case <-s.transitions:
		default:
			break drain
		}
	}
	before := runtimeParkSnapshot(r.engine)
	trigger()
	require.Equal(t, faultOn, runtimeTestReceive(t, ctx, s.transitions), "faulted transition was never applied")
	_ = runtimeTestReceive(t, ctx, r.Faulted())
	require.ErrorIs(t, r.FaultErr(), ErrCommitFailed)
	// Real executions report after the contain-stop; without it the runner never drains
	// and Close ends only by ctx expiry (10 s a class). Close returns on r.exited, closed
	// only AFTER failCommit's restore: the sync point the snapshot requires.
	e.reportAll(Result{State: StateCancelled})
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
	require.Equal(t, before, runtimeParkSnapshot(r.engine), "failed commit left the Engine advanced")
	require.Len(t, e.starts, 0, "start dispatched behind a failed commit")
}

// runtimeParkFaultRetireDriver retires the parked driver via a REAL stale W
// completion (dropped, handle terminated); routed by launch.ID.
func runtimeParkFaultRetireDriver(t *testing.T, s *runtimeParkFaultScene, _ *runtimeTestAttempt, token uint64) {
	t.Helper()
	node := s.r.attempts[token].launch.ID
	parked := s.e.attempt(node)
	if parked == nil {
		t.Fatalf("no recorded attempt for %s", node)
	}
	parked.report(Result{State: StateCompleted})
	runtimeTestReceive(t, s.ctx, s.completions)
	h := s.r.attempts[token].handle
	h.mu.Lock()
	terminated := h.terminated
	h.mu.Unlock()
	require.True(t, terminated, "stale W completion did not terminate the driver")
}

// TestRuntimeParkCommitFaultRestoresEngine pins the RUNTIME half of D2 on the
// REAL intake: park inputs, competitor admits, Stop/Deadline ± pending C.
func TestRuntimeParkCommitFaultRestoresEngine(t *testing.T) {
	t.Run("park-input-published", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventParkPublished, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			v := runtimeTestView(t, ctx, r, "f.1")
			return "f.1", func() {
				_ = r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1})
			}
		})
	})
	t.Run("settled-competitor-admits-deferred-c", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventSettled, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			// MaxConcurrent is 2: f.1 parks, Y frees the slot to f.3, so at C both
			// slots are held; the DEFERRED admission waits for f.2's Settled.
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask(), runtimeTestTask()))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			a2 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			_ = a2
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{}) // f.3 admitted by Y's freed slot
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1}))
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "f.1", Token: v.Token, Seq: 1}))
			require.True(t, r.engine.nodes["f.1"].parkResume, "C was not deferred behind the competitors")
			return "f.1", func() { // f.2's Settled is the FAULTED transition; f.3's fault-mode completion drains.
				// Multi-start dispatch order is arbitrary: resolve BOTH competitors by launch
				// ID — a FIFO attempt may BE f.1, whose report flag the retire already
				// consumed, leaving the barrier to time out.
				for _, node := range []ID{"f.2", "f.3"} {
					a := s.e.attempt(node)
					if a == nil {
						t.Fatalf("no recorded attempt for %s", node)
					}
					a.report(Result{State: StateCompleted})
				}
			}
		})
	})
	t.Run("capacity-available-admits-refused-claim", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventCapacityAvailable, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			_ = runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1}))
			// C is a pure admission request: a slot is free, so the admit loop admits the continuation.
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "f.1", Token: v.Token, Seq: 1}))
			a3 := runtimeTestReceive(t, ctx, e.starts)
			// Flush setup transitions BEFORE releasing Start: StartRejected cannot exist yet, so it is never discarded.
		drainSetup:
			for {
				select {
				case <-s.transitions:
				default:
					break drainSetup
				}
			}
			// The EXECUTOR refuses the admitted continuation Start with ErrCapacity; the claim stays armed.
			a3.decision <- runtimeTestDecision{err: ErrCapacity}
			require.Equal(t, EventStartRejected, runtimeTestReceive(t, ctx, s.transitions))
			require.True(t, r.engine.nodes["f.1"].parkResume, "the refused claim did not re-arm the resume")
			return "f.1", func() { _ = r.CapacityAvailable(ctx, "") }
		})
	})
	t.Run("deadline-on-charged-w", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventDeadlineExpired, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			task := runtimeTestTask()
			task.Task.Timeout = 5 * time.Second
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, task))
			a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			_ = a
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			return "f.1", func() { s.c.advance(6 * time.Second) }
		})
	})
	t.Run("stop-on-charged-w", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventStopRequested, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			return "f.1", func() { _ = r.Stop(ctx, "f") }
		})
	})
	t.Run("park-input-acknowledged", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventParkAcknowledged, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			// Retire the suspended driver via a real stale completion so the Y barrier passes.
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			return "f.1", func() {
				_ = r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1})
			}
		})
	})
	t.Run("park-input-answer-accepted", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventAnswerAccepted, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
			return "f.1", func() {
				_ = r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1})
			}
		})
	})
	t.Run("park-input-question-expired", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventQuestionExpired, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			// The charged W expires: X latches AND the containment stop arms; all rolls back.
			return "f.1", func() {
				_ = r.parkEvent(ctx, Event{Type: EventQuestionExpired, Node: "f.1", Token: v.Token, Seq: 1})
			}
		})
	})
	t.Run("deadline-on-deferred-a-with-pending-c", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventDeadlineExpired, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			// The item deadline is ABSOLUTE from the first dispatch: C stops no
			// timer, so while f.2/f.3 hold both slots the parked A's item timer
			// fires under the CURRENT token.
			task := runtimeTestTask()
			task.Task.Timeout = 5 * time.Second
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, task, task, task))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{}) // f.2
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{}) // f.3 admitted by Y's freed slot
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1}))
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "f.1", Token: v.Token, Seq: 1}))
			require.True(t, r.engine.nodes["f.1"].parkResume, "C was not deferred behind the competitors")
			return "f.1", func() { s.c.advance(6 * time.Second) }
		})
	})
	t.Run("deadline-on-uncharged-a", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventDeadlineExpired, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			// The item deadline is ABSOLUTE from the first dispatch: after A1 the leaf is
			task := runtimeTestTask()
			task.Task.Timeout = 5 * time.Second
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, task, runtimeTestTask()))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{}) // f.2
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1}))
			return "f.1", func() { s.c.advance(6 * time.Second) }
		})
	})
	t.Run("stop-on-uncharged-a", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventStopRequested, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			// Y returns the unit; A1 converts the leaf to the Answered, uncharged
			// A (no pending C) — the Stop settles A directly.
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1}))
			return "f.1", func() { _ = r.Stop(ctx, "f") }
		})
	})
	t.Run("stop-on-deferred-a-with-pending-c", func(t *testing.T) {
		runtimeParkFaultRollback(t, EventStopRequested, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			// MaxConcurrent is 2: after Y frees f.1's slot, f.3 takes it, so at
			// C both slots are held and the admission is DEFERRED at the Stop.
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask(), runtimeTestTask()))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{}) // f.2
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{}) // f.3 admitted by Y's freed slot
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1}))
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "f.1", Token: v.Token, Seq: 1}))
			require.True(t, r.engine.nodes["f.1"].parkResume, "C was not deferred behind the competitors")
			return "f.1", func() { _ = r.Stop(ctx, "f") }
		})
	})
	t.Run("start-rejected-on-resumed-continuation", func(t *testing.T) {
		// D2 fault class for the RESUMED attempt: with a slot free at C the
		// continuation is ADMITTED directly, the executor refuses its Start with
		// ErrCapacity, and the intake's StartRejected (parkCheckpointEvent
		// unconditional case, applied to a park.PhaseResumed leaf via
		// parkStartRejected) is the transition whose storage commit faults.
		runtimeParkFaultRollback(t, EventStartRejected, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			_ = runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{}) // f.2
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			runtimeParkFaultRetireDriver(t, s, a1, v.Token)
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "f.1", Token: v.Token, Seq: 1}))
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "f.1", Token: v.Token, Seq: 1}))
			// A slot is free (Y returned f.1's unit), so C admits the
			// continuation outright and dispatches its Start.
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "f.1", Token: v.Token, Seq: 1}))
			a3 := runtimeTestReceive(t, ctx, e.starts) // the admitted Resumed continuation
			return "f.1", func() { a3.decision <- runtimeTestDecision{err: ErrCapacity} }
		})
	})
	t.Run("host-closing-on-charged-w", func(t *testing.T) {
		// D2 fault class for EventHostClosing: the leaf sits in the charged W,
		// the owner loop's hostDone case (the real intake behind Close)
		// cancels every root under a checkpoint, and the faulted commit must
		// restore the pre-closing Engine.
		runtimeParkFaultRollbackHost(t, EventHostClosing, func(t *testing.T, s *runtimeParkFaultScene) (ID, func()) {
			r, e, ctx := s.r, s.e, s.ctx
			runtimeTestSubmit(t, ctx, r, "f", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask(), runtimeTestTask()))
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			v := runtimeTestView(t, ctx, r, "f.1")
			require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "f.1", Token: v.Token, Seq: 1}))
			return "f.1", func() { s.cancelHost() }
		})
	})
}

// Held-commit seam of D2: held m.1 delta, n.1's committed delta and the feed rows
// stay pristine against in-place callback mutation; n's own queued transition is a
// charged-W X with NONEMPTY Changed, so the freeze oracle covers both slices.
func TestEngineParkCommitFaultHeldCommitDeltaFrozen(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var committed []ParkRecord
	nCommitted := Transition{}
	nTransition := make(chan Transition, 1)
	comps := make(chan struct{}, 4)
	stopReturned := make(chan runnerMessage, 4)
	r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventParkPublished && tr.Event.Node == "m.1" {
			committed = append([]ParkRecord(nil), tr.Park...)
			entered <- struct{}{}
			<-release
			return nil
		}
		// n.1's OWN X commit: capture Park and Changed for the freeze oracle.
		if tr.Event.Type == EventQuestionExpired && tr.Event.Node == "n.1" {
			nCommitted = Transition{Park: append([]ParkRecord(nil), tr.Park...), Changed: append([]NodeView(nil), tr.Changed...)}
		}
		return nil
	}, &runnerRequestHooks{transitioned: func(tr Transition) {
		if tr.Event.Type == EventQuestionExpired && tr.Event.Node == "n.1" {
			nTransition <- tr
		}
	}, afterMessage: func(m runnerMessage) {
		if m.kind == runnerCompletion {
			comps <- struct{}{}
		}
		if m.kind == runnerStopReturned {
			stopReturned <- m
		}
	}})
	t.Cleanup(func() {
		unblock()
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.Close(closeCtx)
	})
	runtimeTestSubmit(t, ctx, r, "m", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
	bn := runtimeTestSubmit(t, ctx, r, "n", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
	runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	vn := runtimeTestView(t, ctx, r, "n.1")
	require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "n.1", Token: vn.Token, Seq: 1})) // P before the hold
	vm := runtimeTestView(t, ctx, r, "m.1")
	reply := make(chan error, 1)
	go func() {
		reply <- r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "m.1", Token: vm.Token, Seq: 1})
	}()
	runtimeTestReceive(t, ctx, entered) // m.1's commit is HELD, delta captured
	if len(committed) != 1 || committed[0].Phase != park.PhaseWaiting || committed[0].Node != "m.1" {
		t.Fatalf("held delta %+v", committed)
	}
	// While the commit is held, n's charged W expires; its OWN transition queues
	// with a Park delta and nonempty Changed.
	nReply := make(chan error, 1)
	go func() {
		nReply <- r.parkEvent(ctx, Event{Type: EventQuestionExpired, Node: "n.1", Token: vn.Token, Seq: 1})
	}()
	held := runtimeTestReceive(t, ctx, nTransition)
	if len(held.Park) != 1 || held.Park[0].Node != "n.1" || held.Park[0].Phase != park.PhaseExpired {
		t.Fatalf("queued delta %+v", held.Park)
	}
	if len(held.Changed) != 1 || held.Changed[0].ID != "n.1" {
		t.Fatalf("queued Changed %+v", held.Changed)
	}
	expPark := append([]ParkRecord(nil), held.Park...)
	expChanged := append([]NodeView(nil), held.Changed...)
	// Mutate the RETAINED slices IN PLACE while m.1's commit is STILL blocked:
	// neither the held m delta nor n's own commit may observe it.
	held.Park[0].Phase = park.PhaseResumed
	held.Park[0].Seq = 99
	held.Changed[0].State = StateFailed
	held.Changed[0].Outcome = Outcome{State: StateFailed, Code: "mutated"}
	unblock()
	require.NoError(t, runtimeTestReceive(t, ctx, reply))
	require.NoError(t, runtimeTestReceive(t, ctx, nReply))
	if len(committed) != 1 || committed[0].Phase != park.PhaseWaiting || committed[0].Seq != 1 || committed[0].Node != "m.1" {
		t.Fatalf("held delta mutated across the commit window: %+v", committed)
	}
	if !reflect.DeepEqual(expPark, nCommitted.Park) || !reflect.DeepEqual(expChanged, nCommitted.Changed) {
		t.Fatalf("callback mutation reached n.1's commit: park %+v changed %+v", nCommitted.Park, nCommitted.Changed)
	}
	if rec := parkFeedDelta(t, ctx, r, "m.1"); rec.ParkPhase != park.PhaseWaiting || rec.Seq != 1 {
		t.Fatalf("committed feed row %+v", rec)
	}
	if rec := parkFeedDelta(t, ctx, r, "n.1", RecordType(EventQuestionExpired)); rec.ParkPhase != park.PhaseExpired || rec.Seq != 1 {
		t.Fatalf("mutated delta reached the feed: %+v", rec)
	}
	parkRetireDriverAndAck(t, ctx, r, e, comps, vm.Token)
	require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "m.1", Token: vm.Token, Seq: 1}))
	require.NoError(t, r.Stop(ctx, "m"))
	runtimeTestRecord(t, ctx, r, RecordNotice, "m")
	runtimeTestRecord(t, ctx, r, RecordControl, "n.1")
	runtimeTestReceive(t, ctx, stopReturned)
	parkRetireDriverAndAck(t, ctx, r, e, comps, vn.Token) // physical report for the Y fence
	require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "n.1", Token: vn.Token, Seq: 1}))
	if s := runtimeTestWait(t, ctx, bn).State; s != StateFailed {
		t.Fatalf("root n %s", s)
	}
	runtimeTestClose(t, ctx, r)
}
