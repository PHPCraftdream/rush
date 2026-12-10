package jobbatch

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRuntimeCommitEventBarriers(t *testing.T) {
	t.Parallel()
	for _, typ := range []EventType{EventStopRequested, EventRelease, EventCapacityAvailable, EventHostClosing} {
		t.Run(string(typ), func(t *testing.T) {
			t.Parallel()
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
				if tr.Event.Type == typ {
					entered <- struct{}{}
					<-release
				}
				return nil
			})
			b := runtimeTestSubmit(t, ctx, r, "r", OneItem(TaskSpec{Kind: "test"}))
			stopped := make(chan struct{}, 2)
			a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{stop: func(context.Context) error { stopped <- struct{}{}; return nil }})
			if typ == EventRelease {
				runtimeTestFinish(t, ctx, r, a, StateCompleted)
				runtimeTestWait(t, ctx, b)
			}
			before := runtimeTestPage(t, ctx, r)
			reply := make(chan error, 1)
			go func() {
				switch typ {
				case EventStopRequested:
					reply <- r.Stop(ctx, "r")
				case EventRelease:
					reply <- r.Release(ctx, "r")
				case EventCapacityAvailable:
					reply <- r.CapacityAvailable(ctx, "")
				case EventHostClosing:
					reply <- r.Close(ctx)
				}
			}()
			runtimeTestReceive(t, ctx, entered)
			page := runtimeTestPage(t, ctx, r)
			require.Equal(t, before.Head, page.Head, "event published before commit")
			require.Zero(t, page.Final)
			select {
			case <-reply:
				t.Fatal("reply before commit")
			default:
			}
			if typ == EventStopRequested || typ == EventHostClosing {
				runtimeTestReceive(t, ctx, stopped)
			}
			close(release)
			if typ != EventRelease {
				a.report(Result{State: StateCompleted})
				runtimeTestWait(t, ctx, b)
			}
			require.NoError(t, runtimeTestReceive(t, ctx, reply))
			if typ != EventHostClosing {
				runtimeTestClose(t, ctx, r)
			}
		})
	}
}

// A decided-true consumer's Start may not dispatch before the durable
// publication of the transition that closed the decision.
func TestRuntimeCommitDecisionStartAfterPublication(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	var settledHead uint64
	// The hook cannot close over r (declared by the same statement), but it
	// only runs after Submit, by which time owner is set.
	var owner *Runner
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventSettled {
			entered <- struct{}{}
			// Capture the exact feed.head watermark under feed.mu while
			// this hook blocks and BEFORE this transition publishes: each
			// publication appends at least its primary record, so head has
			// not yet advanced past this watermark.
			mu.Lock()
			owner.feed.mu.Lock()
			settledHead = owner.feed.head
			owner.feed.mu.Unlock()
			mu.Unlock()
			<-release
		}
		return nil
	})
	owner = r
	b := runtimeTestSubmit(t, ctx, r, "r", runtimeTestBatch(ModeParallel, NotifyAll,
		logicTestTask("g"), logicTestTask("cd", "g")))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	a.report(Result{State: StateCompleted})
	runtimeTestReceive(t, ctx, entered)
	// Synchronous publication oracle, no channel sampling and no timing
	// window: dispatchProbe runs at the dispatchStart boundary on THIS
	// runner's owner loop and reads the durable publication watermark
	// (feed.head, advanced by publish→appendRecords under feed.mu, the same
	// mutex publication itself uses) under the same feed.mu. While the loop
	// is parked in the commit hook, settledHead is the pre-publication
	// watermark; a dispatch moved to immediately before publication (before
	// appendRecords) observes head == settledHead — no record appended, no
	// advance — and fails right here; the legitimate post-publication
	// dispatch observes head > settledHead because appendRecords happens-
	// before dispatchStart inside publish and this transition appends at
	// least its primary record.
	var observed []Launch
	r.dispatchProbe = func(l Launch) {
		r.feed.mu.Lock()
		head := r.feed.head
		r.feed.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		if head <= settledHead {
			t.Errorf("logical Start %s dispatched before publication (head %d, watermark %d)", l.ID, head, settledHead)
		}
		observed = append(observed, l)
	}
	close(release)
	accepted := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	if accepted.launch.ID != "r.2" {
		t.Fatalf("consumer launch %+v", accepted.launch)
	}
	// Copy/validate the observation and watermark under the lock, then
	// unlock BEFORE any Finish/Wait: the Settled commit hook of a later
	// transition re-enters mu, so holding mu across runtimeTestFinish would
	// deadlock the owner loop against this goroutine.
	mu.Lock()
	count, firstID := len(observed), ID("")
	if count == 1 {
		firstID = observed[0].ID
	}
	mu.Unlock()
	if count != 1 || firstID != "r.2" {
		t.Fatalf("dispatch observations %d (first %s), want exactly r.2", count, firstID)
	}
	runtimeTestFinish(t, ctx, r, accepted, StateCompleted)
	require.Equal(t, StateCompleted, runtimeTestWait(t, ctx, b).State)
	runtimeTestClose(t, ctx, r)
}

func TestRuntimeCommitEmptyDoneBarrier(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var batch *Batch
	r, _, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventSubmit {
			entered <- struct{}{}
			<-release
		}
		return nil
	})
	reply := make(chan *Batch, 1)
	go func() {
		b, _ := r.Submit(ctx, SubmitRequest{Root: "r", Spec: runtimeTestBatch(ModeParallel, NotifyAll)})
		reply <- b
	}()
	runtimeTestReceive(t, ctx, entered)
	// Only the loop writes this map; the hook-entry channel is the read barrier.
	batch = r.batches["r"]
	select {
	case <-batch.Done():
		t.Fatal("Done before commit")
	default:
	}
	close(release)
	require.Equal(t, batch, runtimeTestReceive(t, ctx, reply))
	runtimeTestWait(t, ctx, batch)
	runtimeTestClose(t, ctx, r)
}

func TestRuntimeCommitFaultCloseBounded(t *testing.T) {
	t.Parallel()
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventAdd {
			return ErrCommitFailed
		}
		return nil
	})
	b := runtimeTestSubmit(t, ctx, r, "r", OneItem(TaskSpec{Kind: "test"}))
	stopped := make(chan struct{}, 2)
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{stop: func(context.Context) error { stopped <- struct{}{}; return ErrUnsupported }})
	_, err := r.Add(ctx, AddRequest{Parent: "r", Items: []Spec{runtimeTestTask()}})
	require.ErrorIs(t, err, ErrCommitFailed)
	runtimeTestReceive(t, ctx, stopped)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err = r.Close(cancelled)
	require.ErrorIs(t, err, ErrCommitFailed)
	require.NotErrorIs(t, err, ErrCloseTimeout)
	select {
	case <-b.Done():
		t.Fatal("fault closed live Done")
	default:
	}
	a.report(Result{State: StateCancelled})
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
	require.Empty(t, stopped, "failed containment control retried")
	select {
	case <-e.starts:
		t.Fatal("failed Add dispatched Start")
	default:
	}
}

// waitProcessedParkedCompletion retires a parked leaf's physical driver
// through a REAL stale completion (finding 2: the W/A question supersedes
// it — the report is dropped and the handle terminated) and waits until the
// owner loop has fully processed it, so the Y barrier observes derived
// state, never a synthesized flag.
func waitProcessedParkedCompletion(t *testing.T, ctx context.Context, r *Runner, a *runtimeTestAttempt, done <-chan struct{}) {
	t.Helper()
	a.report(Result{State: StateCompleted})
	runtimeTestReceive(t, ctx, done)
}

func handleTerminated(r *Runner, token uint64) bool {
	h := r.attempts[token].handle
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.terminated
}

// TestRuntimeParkYBarrierIdempotentReplayAndPins pins the Runner-side PARK
// contracts: the physical Y barrier refuses to acknowledge while the
// attempt's driver remains live or pins remain; an exact replay of an
// already applied park edge is a TRUE no-op (no park delta, no publication
// row, no sequence, no settlement); and new Output/Inject pins are refused
// while an unresolved W/A question stands.
func TestRuntimeParkYBarrierIdempotentReplayAndPins(t *testing.T) {
	t.Parallel()
	t.Run("y-barrier-refuses-live-driver-then-accepts-retired", func(t *testing.T) {
		t.Parallel()
		calls := make(chan EventType, 16)
		reportDone := make(chan struct{}, 4)
		r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
			if isParkEvent(tr.Event.Type) {
				calls <- tr.Event.Type
			}
			return nil
		}, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		b := runtimeTestSubmit(t, ctx, r, "r", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
		a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		v := runtimeTestView(t, ctx, r, "r.1")
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "r.1", Token: v.Token, Seq: 1}))
		require.Equal(t, EventParkPublished, runtimeTestReceive(t, ctx, calls))
		// Live driver (registered handle, not terminated): no acknowledge,
		// and the refused Y crossed no publication.
		require.ErrorIs(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "r.1", Token: v.Token, Seq: 1}), ErrInvalidEvent)
		require.Len(t, calls, 0, "barrier-refused Y published")
		waitProcessedParkedCompletion(t, ctx, r, a, reportDone)
		require.True(t, handleTerminated(r, v.Token), "stale W completion did not terminate the driver")
		// The report was dropped: the parked W view stands untouched.
		require.Equal(t, v, runtimeTestView(t, ctx, r, "r.1"), "stale completion settled the parked leaf")
		// Terminated handle, zero pins — the barrier now passes.
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "r.1", Token: v.Token, Seq: 1}))
		require.Equal(t, EventParkAcknowledged, runtimeTestReceive(t, ctx, calls))
		require.Equal(t, v, runtimeTestView(t, ctx, r, "r.1"), "pure phase delta moved the NodeView")
		// A polluted park event is refused whole, with no publication.
		require.ErrorIs(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "r.1", Token: v.Token, Seq: 1, Group: "g"}), ErrInvalidEvent)
		require.Len(t, calls, 0, "rejected park event published")
		// The quiesced W cancels directly at close: the cause is
		// CauseHostClosing, so the disposition settles to causeState →
		// Interrupted (NOT Cancelled; engine_logic.go causeState).
		runtimeTestClose(t, ctx, r)
		require.Equal(t, StateInterrupted, runtimeTestWait(t, ctx, b).State)
	})
	// Engine-validation half only: first contact P needs an accepted Start, so a
	// first-contact leaf never reaches the JOIN guard. Y with no live published
	// question is rejected whole at the seam; a retired, published leaf admits it.
	// The JOIN guard itself is pinned on the charged-R continuation test below.
	t.Run("y-without-live-question-is-engine-rejected", func(t *testing.T) {
		t.Parallel()
		calls := make(chan EventType, 16)
		reportDone := make(chan struct{}, 4)
		r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
			if isParkEvent(tr.Event.Type) {
				calls <- tr.Event.Type
			}
			return nil
		}, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		b := runtimeTestSubmit(t, ctx, r, "j", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
		a := runtimeTestReceive(t, ctx, e.starts)
		hold := make(chan struct{})
		// Hold the driver INSIDE Start: the attempt is dispatched but its
		// Start has not returned: hold the driver inside Start so the
		// pre-P window is observed on real dispatch evidence.
		a.decision <- runtimeTestDecision{execution: &runtimeTestExecution{}, beforeReturn: func() { <-hold }}
		// No P exists yet, so Engine validation fences the Y whole — this is
		// a no-attempt rejection, NOT evidence about the driver-return JOIN.
		require.ErrorIs(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: a.launch.ID, Token: a.launch.Token, Seq: 1}), ErrInvalidEvent)
		require.Len(t, calls, 0, "no-attempt Y published")
		// Observed facts of this pre-P window (context, not a JOIN verdict):
		at := r.attempts[a.launch.Token]
		require.False(t, at.startReturned, "pre-return window: Start still held")
		require.False(t, at.physicalReturn, "pre-return window: Start still held")
		require.Nil(t, at.handle, "no handle can exist before Start returns")
		// P after the real Start return: the accepted-Start fence admits the
		close(hold)
		runtimeTestRecord(t, ctx, r, RecordStarted, a.launch.ID)
		v := runtimeTestView(t, ctx, r, "j.1")
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "j.1", Token: v.Token, Seq: 1}))
		require.Equal(t, EventParkPublished, runtimeTestReceive(t, ctx, calls))
		// The suspended driver's stale completion retires it on real state:
		// report dropped, handle terminated, pins zero.
		a.report(Result{State: StateCompleted})
		runtimeTestReceive(t, ctx, reportDone)
		require.True(t, handleTerminated(r, v.Token), "stale W completion did not terminate the driver")
		// After the real return + retirement the barrier accepts.
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "j.1", Token: v.Token, Seq: 1}))
		require.Equal(t, EventParkAcknowledged, runtimeTestReceive(t, ctx, calls))
		runtimeTestClose(t, ctx, r)
		// CauseHostClosing settles to Interrupted (causeState), not Cancelled.
		require.Equal(t, StateInterrupted, runtimeTestWait(t, ctx, b).State)
	})
	// Same half: with no P the rejection is Engine validation, not the JOIN guard.
	// A physically recorded early report cannot smuggle a no-attempt Y in.
	t.Run("y-without-live-question-rejected-despite-early-report", func(t *testing.T) {
		t.Parallel()
		calls := make(chan EventType, 16)
		reportDone := make(chan struct{}, 4)
		r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
			if isParkEvent(tr.Event.Type) {
				calls <- tr.Event.Type
			}
			return nil
		}, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		b := runtimeTestSubmit(t, ctx, r, "k", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
		a := runtimeTestReceive(t, ctx, e.starts)
		hold := make(chan struct{})
		// A completion callback fires synchronously INSIDE Start, before it
		// returns: the report is physically recorded while Start is still
		// held — the window where the report evidence "appears satisfied"
		// even though no live park question exists to answer.
		a.decision <- runtimeTestDecision{execution: &runtimeTestExecution{}, early: &Result{State: StateCompleted}, beforeReturn: func() { <-hold }}
		runtimeTestReceive(t, ctx, reportDone) // completion processed on the loop
		// No P exists yet: Engine validation rejects the Y whole — the early
		// report changes nothing, because the refusal is a no-attempt fence.
		require.ErrorIs(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: a.launch.ID, Token: a.launch.Token, Seq: 1}), ErrInvalidEvent, "no-attempt Y accepted despite a recorded report")
		require.Len(t, calls, 0, "no-attempt Y published despite a recorded report")
		// Observed facts of this pre-P window (context, not a JOIN verdict):
		at := r.attempts[a.launch.Token]
		require.True(t, at.physicalReport, "precondition: the report was recorded pre-return")
		require.False(t, at.startReturned, "pre-return window: Start still held")
		require.False(t, at.physicalReturn, "pre-return window: Start still held")
		// The real Start return admits the retained report: the leaf settles
		// through the ordinary path — Y stays history, never a barrier pass.
		close(hold)
		runtimeTestRecord(t, ctx, r, RecordSettled, a.launch.ID)
		require.Equal(t, StateCompleted, runtimeTestWait(t, ctx, b).State)
		runtimeTestClose(t, ctx, r)
	})
	t.Run("exact-replays-are-no-ops-not-rejections", func(t *testing.T) {
		t.Parallel()
		var rows int
		var lastSeq uint64
		reportDone := make(chan struct{}, 4)
		r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
			rows += len(tr.Park)
			lastSeq = tr.Sequence
			return nil
		}, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		b := runtimeTestSubmit(t, ctx, r, "d", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
		a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		v := runtimeTestView(t, ctx, r, "d.1")
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "d.1", Token: v.Token, Seq: 1}))
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "d.1", Token: v.Token, Seq: 1}))
		waitProcessedParkedCompletion(t, ctx, r, a, reportDone)
		require.True(t, handleTerminated(r, v.Token), "stale A completion did not terminate the driver")
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "d.1", Token: v.Token, Seq: 1}))
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "d.1", Token: v.Token, Seq: 1}))
		afterC := runtimeTestView(t, ctx, r, "d.1")
		require.EqualValues(t, 2, afterC.Attempts, "continuation admission at C")
		seqAfterC := lastSeq
		// Exact replays of P/A1/C after the accepted full sequence are
		// accepted no-ops: zero park rows, zero sequence, zero view change.
		for _, typ := range []EventType{EventParkPublished, EventAnswerAccepted, EventAnswerConsumed, EventParkAcknowledged} {
			require.NoError(t, r.parkEvent(ctx, Event{Type: typ, Node: "d.1", Token: v.Token, Seq: 1}), typ)
		}
		require.Equal(t, 4, rows, "replays added park rows")
		require.Equal(t, seqAfterC, lastSeq, "replay advanced the durable sequence/commit")
		require.Equal(t, afterC, runtimeTestView(t, ctx, r, "d.1"), "replay moved the view")
		// The continuation runs under the NEW token and settles normally;
		// the settled R receipt stands.
		a2 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		a2.report(Result{State: StateCompleted})
		require.Equal(t, StateCompleted, runtimeTestWait(t, ctx, b).State)
		runtimeTestClose(t, ctx, r)
	})
	t.Run("output-and-inject-pin-guard", func(t *testing.T) {
		t.Parallel()
		reportDone := make(chan struct{}, 4)
		startedPub := make(chan struct{}, 4)
		r, e, _, ctx := runtimeTestNew(t, 2, 64, &runnerRequestHooks{beforeAppend: func(tr Transition) {
			if tr.Event.Type == EventStarted {
				startedPub <- struct{}{}
			}
		}, afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		b := runtimeTestSubmit(t, ctx, r, "p", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
		a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	drainStarted:
		for {
			select {
			case <-startedPub:
			default:
				break drainStarted
			}
		}
		v := runtimeTestView(t, ctx, r, "p.1")
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "p.1", Token: v.Token, Seq: 1}))
		// While the W question stands, a new Output/Inject pin could
		// invalidate the Y quiescence barrier: refused.
		_, err := r.Output(ctx, "p.1", 0)
		require.ErrorIs(t, err, ErrInvalidEvent)
		require.ErrorIs(t, r.Inject(ctx, "p.1", json.RawMessage(`{}`)), ErrInvalidEvent)
		waitProcessedParkedCompletion(t, ctx, r, a, reportDone)
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "p.1", Token: v.Token, Seq: 1}))
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "p.1", Token: v.Token, Seq: 1}))
		// The A receipt is equally unresolved: the guard still stands.
		_, err = r.Output(ctx, "p.1", 0)
		require.ErrorIs(t, err, ErrInvalidEvent)
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "p.1", Token: v.Token, Seq: 1}))
		// C admitted the continuation under a NEW token; the guard is bound
		// to the unresolved question, not to the leaf forever: Output now
		// selects and pins the CONTINUATION's execution.
		a2 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		runtimeTestReceive(t, ctx, startedPub) // the continuation's Started is published
		if _, err := r.Output(ctx, "p.1", 0); err != nil {
			t.Fatalf("output after consume: %v", err)
		}
		runtimeTestFinish(t, ctx, r, a2, StateCompleted)
		require.Equal(t, StateCompleted, runtimeTestWait(t, ctx, b).State)
		runtimeTestClose(t, ctx, r)
	})
	// The REAL driver-return JOIN regression (acceptance round 3, item a):
	// a full park attempt P/Y/A1/C arms a charged R continuation under a
	// NEW token whose Start is still held inside Executor.Start
	// (beforeReturn). Stop latches CauseStop on the charged R; the
	// containment Y (continuation token, same Seq) is engine-valid — the
	// L-table admits an ack on a charged R with a latched cause — so its
	// rejection must come from the Runner's owner-loop start-return JOIN,
	// before the sequence or any publication moves. Only after the Start
	// physically returns, its Started publication lands, the containment
	// stop actually returns with all pins released, and a REAL stale
	// completion (dropped by the charged-R containment contract, driver
	// terminated — no synthetic flags) provides physical evidence does the
	// retry Y pass — accepted exactly once.
	t.Run("y-join-charged-r-pre-return-rejected-then-accepted-once", func(t *testing.T) {
		t.Parallel()
		calls := make(chan EventType, 16)
		var rows int
		var lastSeq uint64
		reportDone := make(chan struct{}, 4)
		startedPub := make(chan struct{}, 8)
		stopReturned := make(chan struct{}, 4)
		r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
			if isParkEvent(tr.Event.Type) {
				calls <- tr.Event.Type
			}
			rows += len(tr.Park)
			lastSeq = tr.Sequence
			return nil
		}, &runnerRequestHooks{beforeAppend: func(tr Transition) {
			switch tr.Event.Type {
			case EventStarted:
				startedPub <- struct{}{}
			}
		}, afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
			if m.kind == runnerStopReturned {
				stopReturned <- struct{}{}
			}
		}})
		b := runtimeTestSubmit(t, ctx, r, "g", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
		a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		runtimeTestReceive(t, ctx, startedPub) // the first admission's Started publication, drained
		v1 := runtimeTestView(t, ctx, r, "g.1")
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "g.1", Token: v1.Token, Seq: 1}))
		require.Equal(t, EventParkPublished, runtimeTestReceive(t, ctx, calls))
		// Retire the suspended W driver with a REAL stale completion so the
		// W quiescence barrier passes on derived state.
		parkRetireDriverAndAck(t, ctx, r, e, reportDone, v1.Token)
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "g.1", Token: v1.Token, Seq: 1}))
		require.Equal(t, EventParkAcknowledged, runtimeTestReceive(t, ctx, calls))
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "g.1", Token: v1.Token, Seq: 1}))
		require.Equal(t, EventAnswerAccepted, runtimeTestReceive(t, ctx, calls))
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "g.1", Token: v1.Token, Seq: 1}))
		require.Equal(t, EventAnswerConsumed, runtimeTestReceive(t, ctx, calls))
		// The C admission dispatched the continuation through the ordinary
		// admit loop: hold its Start INSIDE the executor, pre-return.
		a2 := runtimeTestReceive(t, ctx, e.starts)
		require.NotEqual(t, a1.launch.Token, a2.launch.Token, "the continuation runs under a new token")
		hold := make(chan struct{})
		stopped := make(chan struct{}, 2)
		releaseStop := make(chan struct{})
		a2.decision <- runtimeTestDecision{execution: &runtimeTestExecution{stop: func(context.Context) error { stopped <- struct{}{}; <-releaseStop; return nil }}, beforeReturn: func() { <-hold }}
		v2 := runtimeTestView(t, ctx, r, "g.1")
		require.NotEqual(t, v1.Token, v2.Token, "the published view selects the continuation token")
		// Stop latches CauseStop on the charged R while its Start is held:
		// Cancelling, first cause, a real CommandStopLeaf, R receipt intact.
		require.NoError(t, r.Stop(ctx, "g"))
		v2 = runtimeTestView(t, ctx, r, "g.1")
		require.Equal(t, CauseStop, v2.Cause)
		require.Equal(t, StateCancelling, v2.State)
		at := r.attempts[v2.Token]
		require.False(t, at.startReturned, "precondition: the continuation Start is still held")
		require.False(t, at.physicalReturn, "precondition: the continuation Start is still held")
		seqBefore, rowsBefore := lastSeq, rows
		require.Len(t, calls, 0)
		// The JOIN barrier must reject the pre-return containment Y whole —
		// the engine L-table would admit it, so this rejection is the
		// Runner's start-not-returned fence — with no sequence and no
		// publication.
		err := r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "g.1", Token: v2.Token, Seq: 1})
		require.ErrorIs(t, err, ErrInvalidEvent,
			"the return barrier must reject a pre-return containment Y")
		require.ErrorContains(t, err, "park Y barrier: start not returned",
			"the rejection must come from the owner-loop start-return JOIN, not a later physical fence")
		require.Len(t, calls, 0, "barrier-refused Y published")
		require.Equal(t, rowsBefore, rows, "barrier-refused Y added park rows")
		require.Equal(t, seqBefore, lastSeq, "barrier-refused Y advanced the sequence")
		// A REAL completion arrives while Start is still held: the charged-R
		// containment contract retires it (dropped, driver terminated), so
		// the leaf is NOT settled before its containment Y.
		a2.report(Result{State: StateCancelled})
		runtimeTestReceive(t, ctx, reportDone)
		require.True(t, at.physicalReport, "precondition: the physical report was recorded, not faked")
		require.Nil(t, at.handle, "no handle can exist before Start returns")
		// Let Start return: the Started publication and the queued
		// containment stop are real, observed publications on this runner.
		close(hold)
		runtimeTestReceive(t, ctx, startedPub)
		require.True(t, handleTerminated(r, v2.Token), "registration did not terminate the driver carrying the stale report")
		runtimeTestReceive(t, ctx, stopped) // the containment stop is running and holds its pin
		// Start HAS returned and the report is recorded, but the stop pin lasts:
		// the pin fence of the barrier refuses Y whole (the Started publication
		// already advanced the sequence, so the baseline is taken here).
		seqPin, rowsPin := lastSeq, rows
		err = r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "g.1", Token: v2.Token, Seq: 1})
		require.ErrorIs(t, err, ErrInvalidEvent, "Y accepted while the stop pin is held")
		require.ErrorContains(t, err, "pins=1", "the refusal must come from the pin fence")
		require.Len(t, calls, 0, "pin-refused Y published")
		require.Equal(t, rowsPin, rows, "pin-refused Y added park rows")
		require.Equal(t, seqPin, lastSeq, "pin-refused Y advanced the sequence")
		close(releaseStop)
		runtimeTestReceive(t, ctx, stopReturned) // the stop goroutine released its pin after the answer
		h := r.attempts[v2.Token].handle
		h.mu.Lock()
		pins, terminated := h.pins, h.terminated
		h.mu.Unlock()
		require.Zero(t, pins, "the returned containment stop left a pin")
		require.True(t, terminated)
		// The retry Y passes the barrier on real evidence and is applied
		// exactly once: a second identical containment Y is stale (L10),
		// refused whole with no rows, no sequence and no publication.
		require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "g.1", Token: v2.Token, Seq: 1}))
		require.Equal(t, EventParkAcknowledged, runtimeTestReceive(t, ctx, calls))
		seqAfterY, rowsAfterY := lastSeq, rows
		// The replayed Y is stale against a leaf the accepted Y already
		// settled: typed ErrTerminal (the generic terminal gate precedes park
		// validation), no rows, no sequence, no publication.
		require.ErrorIs(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "g.1", Token: v2.Token, Seq: 1}), ErrTerminal)
		require.Equal(t, seqAfterY, lastSeq, "the replayed Y advanced the sequence")
		require.Equal(t, rowsAfterY, rows, "the replayed Y added park rows")
		require.Len(t, calls, 0, "the replayed Y published")
		// Trace: P arms W charged → Y releases the unit → A1 → C: the admit loop
		// arms R charged under a NEW token → Stop latches CauseStop (Cancelling +
		// CommandStopLeaf, no park row) → the charged-R completion is stale
		// containment evidence → the pin-refused Y above, then Y(cont) releases the
		// unit once. No Close: that Y settles the uncharged, quiesced leaf directly
		// to the latched cause state (L9/B5), with no extra stop command.
		v := runtimeTestView(t, ctx, r, "g.1")
		require.Equal(t, StateCancelled, v.State)
		require.Equal(t, CauseStop, v.Cause)
		require.Equal(t, StateCancelled, runtimeTestWait(t, ctx, b).State)
	})
}

// The speculative-C pin race: while C is APPLIED but its durable commit is
// still held, the continuation's R phase is live under a NEW token while the
// PUBLISHED view still selects the stale pre-C token — Output must be
// refused without taking any pin, and only after the commit publishes (and
// the continuation dispatches) may the new execution be pinned.
func TestRuntimeParkHeldCommitPinRace(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	reportDone := make(chan struct{}, 4)
	outputAccepted := make(chan struct{}, 4)
	startedPub := make(chan struct{}, 4)
	r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventAnswerConsumed {
			entered <- struct{}{}
			<-release
		}
		return nil
	}, &runnerRequestHooks{accepted: func(q *runnerRequest) {
		if q.op == runnerRequestOutput && q.node == "w.1" {
			outputAccepted <- struct{}{}
		}
	}, beforeAppend: func(tr Transition) {
		if tr.Event.Type == EventStarted {
			startedPub <- struct{}{}
		}
	}, afterMessage: func(m runnerMessage) {
		if m.kind == runnerCompletion {
			reportDone <- struct{}{}
		}
	}})
	b := runtimeTestSubmit(t, ctx, r, "w", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	v := runtimeTestView(t, ctx, r, "w.1") // the OLD, published admission token
	require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "w.1", Token: v.Token, Seq: 1}))
	waitProcessedParkedCompletion(t, ctx, r, a, reportDone)
	require.NoError(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "w.1", Token: v.Token, Seq: 1}))
	require.NoError(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "w.1", Token: v.Token, Seq: 1}))
	// Drain the setup's own Started publication signal; the next one is the
	// continuation's (its accept barrier alone matches the FIRST RecordStarted
	// row, which belongs to the original admission).
drainStarted:
	for {
		select {
		case <-startedPub:
		default:
			break drainStarted
		}
	}
	reply := make(chan error, 1)
	go func() {
		reply <- r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "w.1", Token: v.Token, Seq: 1})
	}()
	runtimeTestReceive(t, ctx, entered) // C applied, commit HELD: R live, publication pending
	// Output request replies are FENCED behind the oldest (held) commit, so
	// the call must be driven off the test goroutine: a synchronous Output
	// here would deadlock against the commit hook's <release below.
	outputReply := make(chan error, 1)
	go func() {
		_, err := r.Output(ctx, "w.1", 0)
		outputReply <- err
	}()
	// The accepted barrier proves the owner loop processed the Output
	// request (its answer is queued behind the held publication).
	runtimeTestReceive(t, ctx, outputAccepted)
	// The published view still selects the stale pre-C token: Output must
	// be refused with ErrInvalidEvent — same exact owner-loop path.
	// Deterministic no-reply assert: the fenced reply can only be delivered
	// after the held commit finishes, and release is still open.
	select {
	case err := <-outputReply:
		t.Fatalf("output replied before the held commit released: %v", err)
	default:
	}
	// The refusal took NO pin on the old execution.
	h := r.attempts[v.Token].handle
	h.mu.Lock()
	pins := h.pins
	h.mu.Unlock()
	if pins != 0 {
		t.Fatalf("refused output pinned the old execution: %d", pins)
	}
	close(release)
	if err := runtimeTestReceive(t, ctx, outputReply); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("output over stale published token: %v", err)
	}
	// The committed continuation dispatches at publication; the published
	// view now selects its NEW token and the new execution may be pinned.
	a2 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	runtimeTestReceive(t, ctx, startedPub) // the continuation's Started is PUBLISHED
	if _, err := r.Output(ctx, "w.1", 0); err != nil {
		t.Fatalf("output over the committed continuation: %v", err)
	}
	runtimeTestFinish(t, ctx, r, a2, StateCompleted)
	require.Equal(t, StateCompleted, runtimeTestWait(t, ctx, b).State)
	runtimeTestClose(t, ctx, r)
}

// A completion callback may fire synchronously INSIDE Executor.Start, before
// Start returns: the completion message precedes runnerStartReturned in the
// inbox, so the attempt retains a physical report while the handle does not
// exist yet. (Hand-trace: P requires an accepted leaf, which implies the
// handle is already registered and messages drain in order — so this report
// can never be a parked W/A supersede; it is a retained pre-acceptance
// report that settles at Start-return.) The registration must terminate the
// physically-reported driver on the non-durable path too, or a Y barrier
// could stay blocked forever.
func TestRuntimeParkEarlyReportRegistrationTerminates(t *testing.T) {
	t.Parallel()
	r, e, _, ctx := runtimeTestNew(t, 2, 64, nil)
	b := runtimeTestSubmit(t, ctx, r, "j", OneItem(TaskSpec{Kind: "controlled"}))
	a := runtimeTestReceive(t, ctx, e.starts)
	a.decision <- runtimeTestDecision{execution: &runtimeTestExecution{}, early: &Result{State: StateCompleted}}
	runtimeTestRecord(t, ctx, r, RecordSettled, a.launch.ID)
	h := r.attempts[a.launch.Token].handle
	h.mu.Lock()
	terminated := h.terminated
	h.mu.Unlock()
	if !terminated {
		t.Fatal("registration left a physically-reported driver unterminated")
	}
	if s := runtimeTestWait(t, ctx, b).State; s != StateCompleted {
		t.Fatalf("early-report flow %s", s)
	}
	runtimeTestClose(t, ctx, r)
}

// The exported DeliverParkEvent intake must drive the REAL Runner through the
// identical owner-loop intake, validation, ordering and fault fencing as the
// unexported parkEvent path: a complete legal P/Y/A1/C sequence (with the Y
// quiescence proved by a REAL retired driver) publishes the same ordered
// commit sequence and admits C's continuation.
func TestRuntimeParkDeliverExportedFullSequence(t *testing.T) {
	t.Parallel()
	calls := make(chan EventType, 16)
	reportDone := make(chan struct{}, 4)
	r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
		if isParkEvent(tr.Event.Type) {
			calls <- tr.Event.Type
		}
		return nil
	}, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
		if m.kind == runnerCompletion {
			reportDone <- struct{}{}
		}
	}})
	b := runtimeTestSubmit(t, ctx, r, "d", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	v := runtimeTestView(t, ctx, r, "d.1")
	require.NoError(t, r.DeliverParkEvent(ctx, Event{Type: EventParkPublished, Node: "d.1", Token: v.Token, Seq: 1}))
	require.Equal(t, EventParkPublished, runtimeTestReceive(t, ctx, calls))
	parkRetireDriverAndAck(t, ctx, r, e, reportDone, v.Token)
	require.NoError(t, r.DeliverParkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "d.1", Token: v.Token, Seq: 1}))
	require.Equal(t, EventParkAcknowledged, runtimeTestReceive(t, ctx, calls))
	require.NoError(t, r.DeliverParkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "d.1", Token: v.Token, Seq: 1}))
	require.Equal(t, EventAnswerAccepted, runtimeTestReceive(t, ctx, calls))
	require.NoError(t, r.DeliverParkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "d.1", Token: v.Token, Seq: 1}))
	require.Equal(t, EventAnswerConsumed, runtimeTestReceive(t, ctx, calls))
	a2 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	require.NotEqual(t, a.launch.Token, a2.launch.Token, "C admitted the continuation under a new token")
	runtimeTestFinish(t, ctx, r, a2, StateCompleted)
	require.Equal(t, StateCompleted, runtimeTestWait(t, ctx, b).State)
	runtimeTestClose(t, ctx, r)
}

// A non-park event must be refused with ErrUnsupported BEFORE the owner loop:
// the request never queues on the loop, no sequence advances, no commit runs,
// and nothing is published.
func TestRuntimeParkDeliverRejectsNonPark(t *testing.T) {
	t.Parallel()
	r, e, _, ctx := runtimeTestCommitHooks(t, func(_ context.Context, tr Transition) error {
		if isParkEvent(tr.Event.Type) {
			t.Errorf("park commit hook ran: %s", tr.Event.Type)
		}
		return nil
	}, &runnerRequestHooks{queued: func(q *runnerRequest) {
		if q.event.Type == EventStopRequested {
			t.Error("rejected non-park event reached the owner loop queue")
		}
	}})
	b := runtimeTestSubmit(t, ctx, r, "n", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	before := runtimeTestPage(t, ctx, r)
	err := r.DeliverParkEvent(ctx, Event{Type: EventStopRequested, Node: "n.1"})
	require.ErrorIs(t, err, ErrUnsupported)
	require.Equal(t, before.Head, runtimeTestPage(t, ctx, r).Head, "rejected event moved publication")
	runtimeTestFinish(t, ctx, r, a, StateCompleted)
	runtimeTestWait(t, ctx, b)
	runtimeTestClose(t, ctx, r)
}

// A stale-token refused event produces identical results through the exported
// method and the unexported path: the same ErrInvalidEvent refusal from the
// engine's park validation, with no state change between the two attempts.
func TestRuntimeParkDeliverStaleTokenIdenticalToParkEvent(t *testing.T) {
	t.Parallel()
	r, e, _, ctx := runtimeTestCommitHooks(t, func(context.Context, Transition) error {
		return nil
	}, nil)
	b := runtimeTestSubmit(t, ctx, r, "s", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	v := runtimeTestView(t, ctx, r, "s.1")
	stale := Event{Type: EventParkAcknowledged, Node: "s.1", Token: v.Token + 1<<20, Seq: 1}
	errUnexported := r.parkEvent(ctx, stale)
	errExported := r.DeliverParkEvent(ctx, stale)
	require.ErrorIs(t, errUnexported, ErrInvalidEvent)
	require.ErrorIs(t, errExported, ErrInvalidEvent)
	require.Equal(t, errUnexported.Error(), errExported.Error(),
		"exported and unexported stale-token refusals differ")
	runtimeTestFinish(t, ctx, r, a, StateCompleted)
	runtimeTestWait(t, ctx, b)
	runtimeTestClose(t, ctx, r)
}
