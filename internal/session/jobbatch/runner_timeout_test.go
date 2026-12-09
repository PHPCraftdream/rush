package jobbatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/park"
)

// §§3.1.2/4.5: timeout must claim the one-shot result before cancellation
// wakes an executor returning ctx.Err. Force that schedule without sleeps.
func TestRuntimeTimeoutClaimsBeforeCancel(t *testing.T) {
	for _, op := range []string{"stop", "dispose"} {
		t.Run(op, func(t *testing.T) {
			wrong := 0
			for i := 0; i < 200; i++ {
				returned := make(chan struct{}, 1)
				hooks := &runnerRequestHooks{
					timeoutCancel:   func(cancel context.CancelFunc) { cancel(); <-returned },
					controlReturned: func() { returned <- struct{}{} },
				}
				r, e, c, ctx := runtimeTestNew(t, 1, 128, hooks)
				entered := make(chan struct{}, 1)
				call := func(c context.Context) error { entered <- struct{}{}; <-c.Done(); return c.Err() }
				x := &runtimeTestExecution{}
				if op == "stop" {
					x.stop = call
				} else {
					x.dispose = call
				}
				b := runtimeTestSubmit(t, ctx, r, "R", OneItem(TaskSpec{Kind: "controlled"}))
				a := runtimeTestAccept(t, ctx, r, e, x)
				if op == "stop" {
					if err := r.Stop(ctx, a.launch.ID); err != nil {
						t.Fatal(err)
					}
				} else {
					runtimeTestFinish(t, ctx, r, a, StateCompleted)
					runtimeTestWait(t, ctx, b)
					if err := r.Release(ctx, "R"); err != nil {
						t.Fatal(err)
					}
				}
				runtimeTestReceive(t, ctx, entered)
				runtimeTestReceive(t, ctx, c.armed)
				c.advance(50 * time.Second)
				if op == "stop" {
					rec := runtimeTestRecord(t, ctx, r, RecordControl, a.launch.ID)
					if rec.Code != CodeStopTimeout {
						wrong++
					}
					runtimeTestFinish(t, ctx, r, a, StateCompleted)
					runtimeTestWait(t, ctx, b)
					runtimeTestClose(t, ctx, r)
				} else {
					err := r.Close(ctx)
					var d *DisposeError
					if !errors.As(err, &d) || len(d.Failures) != 1 {
						t.Fatal(err)
					}
					if d.Failures[0].Code != CodeDisposeTimeout {
						wrong++
					}
					if again := r.Close(ctx); again.Error() != err.Error() {
						t.Fatal(again)
					}
				}
			}
			if wrong != 0 {
				t.Fatalf("%s: cancellation won %d/200 timeout latches", op, wrong)
			}
		})
	}
}

// TestRuntimeParkItemDeadline pins the PARK item-deadline contract (dormant
// lane): the deadline is ABSOLUTE from the FIRST Start — C never stops the
// timer while a competitor holds capacity, the continuation dispatch arms
// the REMAINING time under the continuation token, a capacity-refused claim
// keeps/restores the same absolute deadline, and a fired deadline_expired
// carries the leaf's CURRENT admission token (the Engine accepts it for a
// Pending parked A with a refused claim).
func TestRuntimeParkItemDeadline(t *testing.T) {
	t.Run("continuation-arms-remaining-time", func(t *testing.T) {
		reportDone := make(chan struct{}, 4)
		r, e, c, ctx := runtimeTestNew(t, 1, 64, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		bt := runtimeTestSubmit(t, ctx, r, "t", OneItem(TaskSpec{Kind: "controlled", Timeout: 5 * time.Second}))
		t1 := runtimeTestReceive(t, ctx, c.armed)
		at := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		v := runtimeTestView(t, ctx, r, "t.1")
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "t.1", Token: v.Token, Seq: 1}))
		waitProcessedParkedCompletion(t, ctx, r, at, reportDone)
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "t.1", Token: v.Token, Seq: 1}))
		c.advance(1 * time.Second) // one second of the item deadline burned while parked
		// A fresh rival takes the returned slot; the continuation is only a
		// pending request at C.
		bc := runtimeTestSubmit(t, ctx, r, "c", OneItem(TaskSpec{Kind: "controlled"}))
		c1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "t.1", Token: v.Token, Seq: 1}))
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "t.1", Token: v.Token, Seq: 1}))
		// C must NOT stop the item timer while the competitor holds capacity.
		c.mu.Lock()
		stillArmed := t1.active
		c.mu.Unlock()
		if !stillArmed {
			t.Fatal("C stopped the parked item's timer while a competitor held capacity")
		}
		if len(e.starts) != 0 {
			t.Fatal("continuation dispatched while competitor holds capacity")
		}
		// Slot opens: the continuation dispatch arms the REMAINING time
		// (absolute 5s), not a fresh full timeout from now (6s).
		c1.report(Result{State: StateCompleted})
		t2 := runtimeTestReceive(t, ctx, c.armed)
		if t2.at != t1.at {
			t.Fatalf("continuation timer %s, want the absolute deadline %s", t2.at, t1.at)
		}
		// The re-admitted claim is refused capacity: the group is marked
		// blocked and the rejected attempt's timer dies with it, so apply
		// arms exactly ONE node-keyed re-arm keeping the SAME absolute
		// deadline; no retry dispatch occurs while the generation is blocked.
		a2 := runtimeTestReceive(t, ctx, e.starts)
		a2.decision <- runtimeTestDecision{err: &runtimeTestCodeError{capacity: true}}
		tr := runtimeTestReceive(t, ctx, c.armed) // node-keyed refusal re-arm
		if tr.at != t1.at {
			t.Fatalf("refused claim re-arm %s, want absolute %s", tr.at, t1.at)
		}
		if len(e.starts) != 0 {
			t.Fatal("retry dispatched while the group generation is blocked")
		}
		// CapacityAvailable releases the blocked generation: the retry is
		// dispatched under the SAME absolute deadline (D2 rollback contract
		// covers this exact event).
		requireNoParkErr(t, r.CapacityAvailable(ctx, ""))
		t3 := runtimeTestReceive(t, ctx, c.armed) // retry attempt timer
		if t3.at != t1.at {
			t.Fatalf("retry timer %s, want absolute %s", t3.at, t1.at)
		}
		a3 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		runtimeTestFinish(t, ctx, r, a3, StateCompleted)
		if s := runtimeTestWait(t, ctx, bt).State; s != StateCompleted {
			t.Fatalf("root t %s", s)
		}
		if s := runtimeTestWait(t, ctx, bc).State; s != StateCompleted {
			t.Fatalf("root c %s", s)
		}
		runtimeTestClose(t, ctx, r)
	})
	t.Run("deadline-fires-under-current-token", func(t *testing.T) {
		reportDone := make(chan struct{}, 8)
		r, e, c, ctx := runtimeTestNew(t, 1, 64, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		bd := runtimeTestSubmit(t, ctx, r, "d", OneItem(TaskSpec{Kind: "controlled", Timeout: 5 * time.Second}))
		t1 := runtimeTestReceive(t, ctx, c.armed)
		a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		v1 := runtimeTestView(t, ctx, r, "d.1")
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "d.1", Token: v1.Token, Seq: 1}))
		waitProcessedParkedCompletion(t, ctx, r, a1, reportDone)
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "d.1", Token: v1.Token, Seq: 1}))
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "d.1", Token: v1.Token, Seq: 1}))
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "d.1", Token: v1.Token, Seq: 1}))
		runtimeTestReceive(t, ctx, c.armed) // continuation attempt timer
		a2 := runtimeTestReceive(t, ctx, e.starts)
		a2.decision <- runtimeTestDecision{err: &runtimeTestCodeError{capacity: true}}
		tb := runtimeTestReceive(t, ctx, c.armed) // node-keyed refusal re-arm (the ONLY re-arm: generation blocked)
		if tb.at != t1.at {
			t.Fatalf("refusal re-arm %s, want absolute %s", tb.at, t1.at)
		}
		if len(e.starts) != 0 {
			t.Fatal("retry dispatched while the group generation is blocked")
		}
		requireNoParkErr(t, r.CapacityAvailable(ctx, ""))
		tc := runtimeTestReceive(t, ctx, c.armed) // retry attempt timer
		a3 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		// Retire the CURRENT attempt's timers (real Stop), so the ONLY timer
		// that can fire is t1 — armed by the FIRST, historical attempt.
		tb.Stop()
		tc.Stop()
		c.advance(6 * time.Second)
		// The fired deadline_expired carries the leaf's CURRENT token, not
		// the historical token the timer was armed under.
		rec := runtimeTestRecord(t, ctx, r, RecordDeadlineExpired, "d.1")
		v3 := runtimeTestView(t, ctx, r, "d.1")
		if rec.Token != v3.Token || v3.Token == v1.Token {
			t.Fatalf("deadline record token %d, view token %d, first token %d", rec.Token, v3.Token, v1.Token)
		}
		if v3.State != StateCancelling || v3.Cause != CauseTimeout || v3.Outcome.Code != "task_deadline" {
			t.Fatalf("deadline view %+v", v3)
		}
		_ = t1
		runtimeTestFinish(t, ctx, r, a3, StateCompleted)
		// Root expectation is the FIXTURE's, not the leaf's cause: a timed-out
		// child under a ModeParallel root whose cause stays CauseNone yields
		// the failed AGGREGATE (engine.go settle counts), while the LEAF is
		// TimedOut with its own task_deadline outcome.
		if s := runtimeTestWait(t, ctx, bd).State; s != StateFailed {
			t.Fatalf("root d %s", s)
		}
		if v := runtimeTestView(t, ctx, r, "d.1"); v.State != StateTimedOut {
			t.Fatalf("final leaf state %s", v.State)
		}
		runtimeTestClose(t, ctx, r)
	})
	// The missing Pending-A expiry class: after C the admitted continuation's
	// claim is REFUSED by the executor (ErrCapacity) — the settled R receipt
	// stays uncharged+quiesced with parkResume re-armed, and the node-keyed
	// re-arm timer (armed by the capacity StartRejected) must EXPIRE the leaf
	// while it sits in that Pending parked A. The fired deadline_expired is
	// node-keyed (no token); the Runner maps it onto the leaf's CURRENT token
	// (park attempt present) and the Engine accepts it for the Pending parked
	// A with a refused claim. Competing timers are stopped so ONLY the node
	// re-arm fires; the ordered callbacks are hand-traced above.
	t.Run("refused-claim-node-timer-expires-pending-a", func(t *testing.T) {
		reportDone := make(chan struct{}, 8)
		r, e, c, ctx := runtimeTestNew(t, 1, 64, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
		}})
		bp := runtimeTestSubmit(t, ctx, r, "p", OneItem(TaskSpec{Kind: "controlled", Timeout: 5 * time.Second}))
		t1 := runtimeTestReceive(t, ctx, c.armed)
		a1 := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
		v1 := runtimeTestView(t, ctx, r, "p.1")
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "p.1", Token: v1.Token, Seq: 1}))
		waitProcessedParkedCompletion(t, ctx, r, a1, reportDone)
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "p.1", Token: v1.Token, Seq: 1}))
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventAnswerAccepted, Node: "p.1", Token: v1.Token, Seq: 1}))
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventAnswerConsumed, Node: "p.1", Token: v1.Token, Seq: 1}))
		runtimeTestReceive(t, ctx, c.armed) // continuation attempt timer
		a2 := runtimeTestReceive(t, ctx, e.starts)
		a2.decision <- runtimeTestDecision{err: &runtimeTestCodeError{capacity: true}}
		tb := runtimeTestReceive(t, ctx, c.armed) // node-keyed refusal re-arm
		if tb.at != t1.at {
			t.Fatalf("refusal re-arm %s, want absolute %s", tb.at, t1.at)
		}
		if len(e.starts) != 0 {
			t.Fatal("retry dispatched while the group generation is blocked")
		}
		if v := runtimeTestView(t, ctx, r, "p.1"); v.State != StatePending {
			t.Fatalf("refused claim left state %s, want Pending", v.State)
		}
		// Retire the FIRST attempt's absolute timer so the ONLY callback that
		// can fire is the node-keyed re-arm (t2 died with the refused attempt).
		t1.Stop()
		c.advance(6 * time.Second)
		rec := runtimeTestRecord(t, ctx, r, RecordDeadlineExpired, "p.1")
		v2 := runtimeTestView(t, ctx, r, "p.1")
		if rec.Token != v2.Token || v2.Token == v1.Token {
			t.Fatalf("deadline record token %d, view token %d, first token %d", rec.Token, v2.Token, v1.Token)
		}
		if v2.State != StateTimedOut || v2.Outcome.Code != "task_deadline" || v2.Cause != CauseTimeout {
			t.Fatalf("pending-A expiry view %+v", v2)
		}
		if a := r.engine.nodes["p.1"].park; a.Phase != park.PhaseCancelled || a.Charged {
			t.Fatalf("pending-A expiry receipt %+v", a)
		}
		// Root: failed aggregate of the timed-out leaf (fixture rule above).
		if s := runtimeTestWait(t, ctx, bp).State; s != StateFailed {
			t.Fatalf("root p %s", s)
		}
		runtimeTestClose(t, ctx, r)
	})
	// Open #2: the stale-completion policy must extend past W/A to a CHARGED
	// X/K disposition. A live Output pin is acquired BEFORE P (new pins are
	// refused once the question stands); the hard deadline latches X charged
	// with the task_deadline outcome; the suspended driver's old completion
	// must then be dropped — never an EventSettled that would beat the
	// only-Y/task_deadline disposition — and new pins stay refused.
	t.Run("charged-x-supersedes-stale-completion", func(t *testing.T) {
		reportDone := make(chan struct{}, 8)
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		stopReturned := make(chan runnerMessage, 1)
		r, e, c, ctx := runtimeTestNew(t, 2, 64, &runnerRequestHooks{afterMessage: func(m runnerMessage) {
			if m.kind == runnerCompletion {
				reportDone <- struct{}{}
			}
			if m.kind == runnerStopReturned {
				stopReturned <- m
			}
		}})
		x := &runtimeTestExecution{read: func(context.Context, uint64) (OutputChunk, error) {
			entered <- struct{}{}
			<-release
			return OutputChunk{EOF: true}, nil
		}}
		bx := runtimeTestSubmit(t, ctx, r, "x", OneItem(TaskSpec{Kind: "controlled", Timeout: 5 * time.Second}))
		a := runtimeTestAccept(t, ctx, r, e, x)
		v := runtimeTestView(t, ctx, r, "x.1")
		readDone := make(chan error, 1)
		go func() { _, err := r.Output(ctx, "x.1", 0); readDone <- err }()
		runtimeTestReceive(t, ctx, entered) // pin held on the live execution
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventParkPublished, Node: "x.1", Token: v.Token, Seq: 1}))
		c.advance(6 * time.Second) // hard item deadline
		runtimeTestRecord(t, ctx, r, RecordDeadlineExpired, "x.1")
		vd := runtimeTestView(t, ctx, r, "x.1")
		if vd.Cause != CauseTimeout || vd.Outcome.Code != "task_deadline" {
			t.Fatalf("deadline view %+v", vd)
		}
		if pa := r.engine.nodes["x.1"].park; pa.Phase != park.PhaseExpired || !pa.Charged {
			t.Fatalf("X receipt %+v", pa)
		}
		if _, err := r.Output(ctx, "x.1", 0); !errors.Is(err, ErrInvalidEvent) {
			t.Fatalf("new pin during charged disposition: %v", err)
		}
		// The suspended driver's OLD completion after the charged disposition:
		// dropped, handle terminated, no EventSettled row, phase stays X.
		a.report(Result{State: StateCompleted})
		runtimeTestReceive(t, ctx, reportDone)
		for _, rec := range runtimeTestPage(t, ctx, r).Records {
			if rec.Type == RecordSettled && rec.Node == "x.1" {
				t.Fatal(rec)
			}
		}
		if pa := r.engine.nodes["x.1"].park; pa.Phase != park.PhaseExpired || !pa.Charged {
			t.Fatalf("stale completion moved the X receipt: %+v", pa)
		}
		// Release the pin; the containment stop completes and only the Y
		// returns the unit and settles the disposition (task_deadline stands).
		close(release)
		if err := runtimeTestReceive(t, ctx, readDone); err != nil {
			t.Fatal(err)
		}
		// startOrQueueStop enqueues runnerStopResult (which publishes
		// ControlReported) before dropping the Stop pin, then runnerStopReturned;
		// the handle is terminal here so RecordControl would block on a
		// ControlReported that never comes. Use the already-registered
		// stopReturned barrier (fired after the pin drop) as the physical Stop
		// completion oracle, then Y.
		runtimeTestReceive(t, ctx, stopReturned)
		requireNoParkErr(t, r.parkEvent(ctx, Event{Type: EventParkAcknowledged, Node: "x.1", Token: v.Token, Seq: 1}))
		if s := runtimeTestWait(t, ctx, bx).State; s != StateFailed {
			t.Fatalf("root x %s", s)
		}
		if v := runtimeTestView(t, ctx, r, "x.1"); v.State != StateTimedOut || v.Outcome.Code != "task_deadline" {
			t.Fatalf("final leaf view %+v", v)
		}
		runtimeTestClose(t, ctx, r)
	})
}

func requireNoParkErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("park event: %v", err)
	}
}
