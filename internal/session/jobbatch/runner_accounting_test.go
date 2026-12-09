package jobbatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/park"
)

// W-a/W-b/E9: catches global/group accounting errors and ByGroup aliasing after NewRunner.
func TestRuntimeClosedAndOpenProfiles(t *testing.T) {
	for _, profile := range []string{"closed", "open", "unrankable"} {
		t.Run(profile, func(t *testing.T) {
			ctx := runtimeTestContext(t)
			groups := map[string]int{"agents": 1, "commands": 1}
			limit := 2
			if profile == "closed" {
				groups[""] = 1
				limit = 3
			}
			e := &runtimeTestExecutor{starts: make(chan *runtimeTestAttempt, 32)}
			c := &runtimeTestClock{armed: make(chan *runtimeTestTimer, 128)}
			r, err := newRunnerWithClock(context.Background(), RunnerConfig{Limits: Limits{MaxConcurrent: limit, ByGroup: groups, MaxDepth: 8, MaxNodes: 64}, Executor: e, ControlTimeout: 50 * time.Second, RecordRetention: 256}, c)
			if err != nil {
				t.Fatal(err)
			}
			groups["commands"] = 8
			aBatch := runtimeTestSubmit(t, ctx, r, "A", OneItem(TaskSpec{Kind: "controlled", Group: "agents"}))
			a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			group := ""
			if profile == "unrankable" {
				group = "commands"
			}
			cBatch := runtimeTestSubmit(t, ctx, r, "C", OneItem(TaskSpec{Kind: "controlled", Group: group}))
			waiter := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
			// Messenger owns transport; the separate-root admission predicate is checked here.
			b := runtimeTestSubmit(t, ctx, r, "B", OneItem(TaskSpec{Kind: "controlled", Group: "commands"}))
			var command *runtimeTestAttempt
			if profile == "closed" {
				command = runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
				runtimeTestFinish(t, ctx, r, command, StateCompleted)
				runtimeTestWait(t, ctx, b)
				if err := r.Inject(ctx, waiter.launch.ID, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				if v := runtimeTestView(t, ctx, r, "B.1"); v.State != StatePending || v.Attempts != 0 {
					t.Fatal(v)
				}
				if err := r.Stop(ctx, waiter.launch.ID); err != nil {
					t.Fatal(err)
				}
				runtimeTestRecord(t, ctx, r, RecordControl, waiter.launch.ID)
				if v := runtimeTestView(t, ctx, r, "B.1"); v.State != StatePending {
					t.Fatal("ack freed slot", v)
				}
				runtimeTestFinish(t, ctx, r, waiter, StateCancelled)
				runtimeTestWait(t, ctx, cBatch)
				command = runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
				runtimeTestFinish(t, ctx, r, command, StateCompleted)
				runtimeTestWait(t, ctx, b)
			}
			runtimeTestFinish(t, ctx, r, a, StateCompleted)
			runtimeTestWait(t, ctx, aBatch)
			if profile == "closed" {
				runtimeTestFinish(t, ctx, r, waiter, StateCompleted)
				runtimeTestWait(t, ctx, cBatch)
			}
			runtimeTestClose(t, ctx, r)
		})
	}
}

// E9/P2-c: global headroom makes the group cap the only binding budget.
// The old profile oracle survives a Runtime cap=8 mutant; this case kills it.
func TestRuntimeGroupOnlyBindingOwnership(t *testing.T) {
	ctx := runtimeTestContext(t)
	groups := map[string]int{"agents": 1, "commands": 1}
	e := &runtimeTestExecutor{starts: make(chan *runtimeTestAttempt, 32)}
	r, err := NewRunner(context.Background(), RunnerConfig{Limits: Limits{MaxConcurrent: 16, ByGroup: groups, MaxDepth: 8, MaxNodes: 64}, Executor: e, ControlTimeout: time.Second, RecordRetention: 128})
	if err != nil {
		t.Fatal(err)
	}
	groups["commands"] = 8
	task := Spec{Task: &TaskSpec{Kind: "controlled", Group: "commands"}}
	b := runtimeTestSubmit(t, ctx, r, "R", runtimeTestBatch(ModeParallel, NotifyAll, task, task, task))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	for _, id := range []ID{"R.2", "R.3"} {
		if v := runtimeTestView(t, ctx, r, id); v.State != StatePending || v.Attempts != 0 {
			t.Fatalf("group-only cap breached with free global units: %s state=%s attempts=%d", id, v.State, v.Attempts)
		}
	}
	for range 2 {
		runtimeTestFinish(t, ctx, r, a, StateCompleted)
		a = runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	}
	runtimeTestFinish(t, ctx, r, a, StateCompleted)
	runtimeTestWait(t, ctx, b)
	runtimeTestClose(t, ctx, r)
}

// W-c/W-d: catches hung Stop freeing group units and pending subtree Stop consuming or freeing units.
func TestRuntimeHungGroupAndPendingSubtree(t *testing.T) {
	ctx := runtimeTestContext(t)
	e := &runtimeTestExecutor{starts: make(chan *runtimeTestAttempt, 32)}
	c := &runtimeTestClock{armed: make(chan *runtimeTestTimer, 128)}
	r, err := newRunnerWithClock(context.Background(), RunnerConfig{Limits: Limits{MaxConcurrent: 3, ByGroup: map[string]int{"agents": 1, "commands": 1, "tools": 1}, MaxDepth: 8, MaxNodes: 64}, Executor: e, ControlTimeout: 50 * time.Second, RecordRetention: 256}, c)
	if err != nil {
		t.Fatal(err)
	}
	entered, unblock := make(chan struct{}, 1), make(chan struct{})
	xBatch := runtimeTestSubmit(t, ctx, r, "X", OneItem(TaskSpec{Kind: "controlled", Group: "commands"}))
	x := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{stop: func(context.Context) error { entered <- struct{}{}; <-unblock; return nil }})
	if err := r.Stop(ctx, x.launch.ID); err != nil {
		t.Fatal(err)
	}
	runtimeTestReceive(t, ctx, entered)
	runtimeTestReceive(t, ctx, c.armed)
	c.advance(50 * time.Second)
	runtimeTestRecord(t, ctx, r, RecordControl, x.launch.ID)
	aBatch := runtimeTestSubmit(t, ctx, r, "A", OneItem(TaskSpec{Kind: "controlled", Group: "agents"}))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	b := runtimeTestSubmit(t, ctx, r, "B", runtimeTestBatch(ModeParallel, NotifyAll, Spec{Task: &TaskSpec{Kind: "controlled", Group: "commands"}}, Spec{Task: &TaskSpec{Kind: "controlled", Group: "commands"}}))
	d := runtimeTestSubmit(t, ctx, r, "D", OneItem(TaskSpec{Kind: "controlled", Group: "agents"}))
	tools := runtimeTestSubmit(t, ctx, r, "T", OneItem(TaskSpec{Kind: "controlled", Group: "tools"}))
	tool := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	runtimeTestFinish(t, ctx, r, tool, StateCompleted)
	runtimeTestWait(t, ctx, tools)
	for _, id := range []ID{"B.1", "B.2", "D.1"} {
		if v := runtimeTestView(t, ctx, r, id); v.State != StatePending || v.Attempts != 0 {
			t.Fatal(v)
		}
	}
	if err := r.Stop(ctx, "B"); err != nil {
		t.Fatal(err)
	}
	if s := runtimeTestWait(t, ctx, b); s.Counts.Cancelled != 2 {
		t.Fatal(s)
	}
	if v := runtimeTestView(t, ctx, r, "D.1"); v.State != StatePending {
		t.Fatal(v)
	}
	runtimeTestFinish(t, ctx, r, a, StateCompleted)
	runtimeTestWait(t, ctx, aBatch)
	dependency := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	runtimeTestFinish(t, ctx, r, dependency, StateCompleted)
	runtimeTestWait(t, ctx, d)
	if err := r.Close(runtimeTestCancelled()); !errors.Is(err, ErrCloseTimeout) {
		t.Fatal(err)
	}
	runtimeTestRecord(t, ctx, r, RecordHostClosing, "")
	v := runtimeTestView(t, ctx, r, x.launch.ID)
	if v.Cause != CauseStop || v.State != StateCancelling {
		t.Fatal(v)
	}
	close(unblock)
	runtimeTestFinish(t, ctx, r, x, StateCancelled)
	runtimeTestWait(t, ctx, xBatch)
	runtimeTestClose(t, ctx, r)
}

// TestEngineResumeReducerTree pins the parent-status reduction over parked
// children (joint plan #263 row E, resume design B2/B5): W/A/R phases are
// never settlements, the batch stays running until every direct child is
// terminal, the three park count fields ride the ordinary Counts, and the
// root settles/Dones exactly once through the legacy reduction machinery.
// The RC-E-Reduce revert oracle cases are named inline.
func TestEngineResumeReducerTree(t *testing.T) {
	t.Run("mixed-running-waiting-completed", func(t *testing.T) {
		e := parkTestEngine(t, 4, nil)
		spec := Spec{Batch: &BatchSpec{Mode: ModeParallel, Notify: NotifyAll, MaxParallel: 4, Items: []Spec{
			{Task: &TaskSpec{Kind: "controlled"}}, {Task: &TaskSpec{Kind: "controlled"}},
		}}}
		coreTestApply(t, e, Event{Type: EventSubmit, Root: "r", Spec: spec})
		v1, _ := e.View("r.1")
		v2, _ := e.View("r.2")
		coreTestApply(t, e, Event{Type: EventStarted, Node: "r.1", Token: v1.Token})
		coreTestApply(t, e, Event{Type: EventStarted, Node: "r.2", Token: v2.Token})
		coreTestApply(t, e, Event{Type: EventSettled, Node: "r.2", Token: v2.Token, Result: Result{State: StateCompleted}})
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "r.1", v1.Token, 1))
		// B2: one committed snapshot carries base counts plus the park
		// fields; a waiting child is NOT a settlement (RC-E-Reduce: "treat W
		// as settled" fails here).
		c := parkTestCounts(e, "r")
		if c.Active != 1 || c.Completed != 1 || c.WaitingForAnswer != 1 || c.ParkedCharged != 1 {
			t.Fatalf("waiting counts %+v", c)
		}
		if root, _ := e.View("r"); root.State.Terminal() {
			t.Fatal("root settled behind a waiting child")
		}
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "r.1", v1.Token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "r.1", v1.Token, 1))
		c = parkTestCounts(e, "r")
		if c.AnsweredNotConsumed != 1 || c.ParkedCharged != 0 || c.Active != 1 {
			t.Fatalf("answered counts %+v", c)
		}
		if root, _ := e.View("r"); root.State.Terminal() {
			t.Fatal("root settled behind an answered child")
		}
		// Disposition: the accepted answer is NOT question-TTL-expirable —
		// the item's HARD deadline disposes A through InputCancel (K), latching
		// the task_deadline outcome; the quiesced leaf (its unit returned at
		// Y) settles directly as a timed_out leaf, and the failure family
		// reduces the parallel parent to failed.
		tr := parkTestApply(t, e, Event{Type: EventDeadlineExpired, Node: "r.1", Token: v1.Token})
		if a := e.nodes["r.1"].park; a.Phase != park.PhaseCancelled || a.Charged {
			t.Fatalf("A deadline receipt %+v", a)
		}
		if v, _ := e.View("r.1"); v.Cause != CauseTimeout || v.Outcome.Code != "task_deadline" || v.State != StateTimedOut {
			t.Fatalf("A deadline view %+v", v)
		}
		if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].Root != "r" || tr.SettledRoots[0].State != StateFailed {
			t.Fatalf("root settlement %+v", tr.SettledRoots)
		}
		s := tr.SettledRoots[0].Counts
		if s.Completed != 1 || s.TimedOut != 1 || s.WaitingForAnswer != 0 || s.AnsweredNotConsumed != 0 {
			t.Fatalf("final counts %+v", s)
		}
		// Done-once and notice-once: exactly one root notice of kind root,
		// and SettledRoots appears in this transition only.
		if len(tr.Notices) != 1 || tr.Notices[0].Node != "r" || tr.Notices[0].Kind != KindRoot || tr.Notices[0].State != StateFailed {
			t.Fatalf("notices %+v", tr.Notices)
		}
		if root, _ := e.View("r"); root.State != StateFailed {
			t.Fatalf("root state %s", root.State)
		}
	})
	t.Run("add-independent-work-while-waiting", func(t *testing.T) {
		// B3: adding independent work under a waiting parent neither starts
		// new questions nor clears the wait; the added leaf admits under the
		// ordinary gates (the parked child returned its unit at Y).
		e := parkTestEngine(t, 4, nil)
		spec := Spec{Batch: &BatchSpec{Mode: ModeParallel, Notify: NotifyAll, Items: []Spec{
			{Task: &TaskSpec{Kind: "controlled"}},
		}}}
		coreTestApply(t, e, Event{Type: EventSubmit, Root: "w", Spec: spec})
		v1, _ := e.View("w.1")
		coreTestApply(t, e, Event{Type: EventStarted, Node: "w.1", Token: v1.Token})
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "w.1", v1.Token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "w.1", v1.Token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "w.1", v1.Token, 1))
		tr := parkTestApply(t, e, Event{Type: EventAdd, Parent: "w", Items: []Spec{{Task: &TaskSpec{Kind: "controlled"}}}}) // PARK-aware invariant: an uncharged parked leaf holds no unit.
		if len(tr.Commands) != 1 || tr.Commands[0].Node != "w.2" {
			t.Fatalf("added leaf admission %+v", tr.Commands)
		}
		// Post-A counts: the accepted answer is answered_not_consumed, never
		// a waiting count; the added leaf admitted under the ordinary gates.
		c := parkTestCounts(e, "w")
		if c.Active != 2 || c.AnsweredNotConsumed != 1 || c.WaitingForAnswer != 0 || c.ParkedCharged != 0 {
			t.Fatalf("mixed counts %+v", c)
		}
		// The unit is free, so C wins the ordinary gates and re-charges the
		// continuation without displacing the added leaf (cap 4).
		parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "w.1", v1.Token, 1))
		// No Y on R: a continuation ack is only a latched-cause containment
		// edge, and the resumed leaf here carries no cause.
		if c := parkTestCounts(e, "w"); c.ParkedCharged != 1 || c.AnsweredNotConsumed != 0 || c.WaitingForAnswer != 0 || c.Active != 2 {
			t.Fatalf("resumed counts %+v", c)
		}
		if e.active != 2 {
			t.Fatalf("accounting after resume: %d", e.active)
		}
	})
	t.Run("resumed-child-keeps-parent-open", func(t *testing.T) {
		// R is a leaf/last-event fact, not a batch result: the parent stays
		// running and no notice is re-elected on R (RC-E-Reduce).
		e := parkTestEngine(t, 2, nil)
		spec := Spec{Batch: &BatchSpec{Mode: ModeParallel, Notify: NotifyEach, Items: []Spec{
			{Task: &TaskSpec{Kind: "controlled"}},
		}}}
		coreTestApply(t, e, Event{Type: EventSubmit, Root: "n", Spec: spec})
		v1, _ := e.View("n.1")
		coreTestApply(t, e, Event{Type: EventStarted, Node: "n.1", Token: v1.Token})
		for _, ev := range []Event{
			parkTestEvent(EventParkPublished, "n.1", v1.Token, 1),
			parkTestEvent(EventParkAcknowledged, "n.1", v1.Token, 1),
			parkTestEvent(EventAnswerAccepted, "n.1", v1.Token, 1),
			parkTestEvent(EventAnswerConsumed, "n.1", v1.Token, 1),
		} {
			tr := parkTestApply(t, e, ev)
			if len(tr.Notices) != 0 || len(tr.SettledRoots) != 0 {
				t.Fatalf("resume elected notice/settlement: %+v %+v", tr.Notices, tr.SettledRoots)
			}
		}
		if c := parkTestCounts(e, "n"); c.Active != 1 || c.ParkedCharged != 1 || c.WaitingForAnswer != 0 || c.AnsweredNotConsumed != 0 {
			t.Fatalf("resumed counts %+v", c)
		}
		if root, _ := e.View("n"); root.State != StateRunning {
			t.Fatalf("parent state %s", root.State)
		}
	})
}

// TestEngineParkDeadlineAndFairness pins the round-2 L8/f1 contracts:
// question TTL expires ONLY an unanswered W (A is never TTL-expirable),
// the hard item deadline yields X (W) or K (A) pre-C and cancels the
// continuation post-C while the R receipt stands, and the resume claims
// capacity through the SAME ordered admit loop as fresh work at cap 1.
func TestEngineParkDeadlineAndFairness(t *testing.T) {
	t.Run("answered-is-not-ttl-expirable", func(t *testing.T) {
		// RC-E-Edges revert oracle: reverting the engine's expire gate (or
		// the value's W-only expire) fails this first assertion.
		e := parkTestEngine(t, 2, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		parkTestReject(t, e, parkTestEvent(EventQuestionExpired, "a.1", token, 1))
		if a := e.nodes["a.1"].park; a.Phase != park.PhaseAnswered || !a.Charged {
			t.Fatalf("refused expiry mutated A: %+v", a)
		}
	})
	t.Run("hard-deadline-pre-c-x-for-w-k-for-a", func(t *testing.T) {
		// W + item deadline: X receipt, timed_out cause, containment until Y.
		e := parkTestEngine(t, 2, nil)
		token := parkTestLeaf(t, e, "w", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "w.1", token, 1))
		parkTestApply(t, e, Event{Type: EventDeadlineExpired, Node: "w.1", Token: token})
		if a := e.nodes["w.1"].park; a.Phase != park.PhaseExpired || !a.Charged {
			t.Fatalf("W deadline receipt %+v", a)
		}
		if v, _ := e.View("w.1"); v.Cause != CauseTimeout || v.State != StateCancelling {
			t.Fatalf("W deadline view %+v", v)
		}
		// A + item deadline: K receipt (accepted-aborted), same cause.
		e2 := parkTestEngine(t, 2, nil)
		token2 := parkTestLeaf(t, e2, "k", "")
		parkTestApply(t, e2, parkTestEvent(EventParkPublished, "k.1", token2, 1))
		parkTestApply(t, e2, parkTestEvent(EventAnswerAccepted, "k.1", token2, 1))
		parkTestApply(t, e2, Event{Type: EventDeadlineExpired, Node: "k.1", Token: token2})
		if a := e2.nodes["k.1"].park; a.Phase != park.PhaseCancelled || !a.Charged {
			t.Fatalf("A deadline receipt %+v", a)
		}
	})
	t.Run("deadline-after-c-cancels-continuation-keeps-r", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		for _, ev := range []Event{
			parkTestEvent(EventParkPublished, "a.1", token, 1),
			parkTestEvent(EventParkAcknowledged, "a.1", token, 1),
			parkTestEvent(EventAnswerAccepted, "a.1", token, 1),
			parkTestEvent(EventAnswerConsumed, "a.1", token, 1),
		} {
			parkTestApply(t, e, ev)
		}
		resumed, _ := e.View("a.1")
		parkTestApply(t, e, Event{Type: EventStarted, Node: "a.1", Token: resumed.Token})
		parkTestApply(t, e, Event{Type: EventDeadlineExpired, Node: "a.1", Token: resumed.Token})
		if a := e.nodes["a.1"].park; a.Phase != park.PhaseResumed || !a.Charged {
			t.Fatalf("R receipt rewritten by deadline: %+v", a)
		}
		// The ordinary settle keeps R standing (validate its image).
		parkTestApply(t, e, Event{Type: EventSettled, Node: "a.1", Token: resumed.Token, Result: Result{State: StateCancelled}})
		a := e.nodes["a.1"].park
		if a.Phase != park.PhaseResumed || a.Charged || !a.Quiesced {
			t.Fatalf("settled R receipt %+v", a)
		}
		img := park.ImageOf(*a, "a", "a.1")
		if err := park.ValidateImage(img); err != nil {
			t.Fatalf("settled R image invalid: %v", err)
		}
	})
	t.Run("resume-and-fresh-share-one-ordered-scheduler-at-cap1", func(t *testing.T) {
		// The resume wins the scan ahead of the LATER-queued fresh root
		// (root rank order), and defers to the EARLIER-admitted fresh root.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		// Later-queued fresh work holds the unit; C defers (retains A, no
		// attempt increment), and the settle that frees the unit admits the
		// continuation in the same ordered transition.
		bToken := parkTestLeaf(t, e, "b", "")
		parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1))
		if e.nodes["a.1"].view.Attempts != 1 || e.nodes["a.1"].parkResume != true {
			t.Fatalf("deferred resume state: attempts=%d pending=%v", e.nodes["a.1"].view.Attempts, e.nodes["a.1"].parkResume)
		}
		tr := parkTestApply(t, e, Event{Type: EventSettled, Node: "b.1", Token: bToken, Result: Result{State: StateCompleted}})
		if len(tr.Commands) != 1 || tr.Commands[0].Node != "a.1" || e.nodes["a.1"].park.Phase != park.PhaseResumed {
			t.Fatalf("ordered resume admission: cmds=%+v park=%+v", tr.Commands, e.nodes["a.1"].park)
		}
		parkTestCheckAccounting(t, e)
	})
	t.Run("snapshot-carries-counts-and-actionable-refs-in-one-pass", func(t *testing.T) {
		e := parkTestEngine(t, 2, nil)
		token := parkTestLeaf(t, e, "s", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "s.1", token, 1))
		snap, ok := e.Snapshot("s")
		if !ok || len(snap.ParkQuestions) != 1 || snap.ParkQuestions[0].Phase != park.PhaseWaiting || !snap.ParkQuestions[0].Charged {
			t.Fatalf("W snapshot %+v refs %+v", snap.Counts, snap.ParkQuestions)
		}
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "s.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "s.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "s.1", token, 1))
		snap, _ = e.Snapshot("s")
		if snap.Counts.ParkedCharged != 1 || snap.ParkQuestions[0].Phase != park.PhaseResumed || !snap.ParkQuestions[0].Charged {
			t.Fatalf("post-C snapshot %+v refs %+v", snap.Counts, snap.ParkQuestions)
		}
		parkTestApply(t, e, Event{Type: EventStarted, Node: "s.1", Token: e.nodes["s.1"].view.Token})
		parkTestApply(t, e, Event{Type: EventSettled, Node: "s.1", Token: e.nodes["s.1"].view.Token, Result: Result{State: StateCompleted}})
		snap, _ = e.Snapshot("s")
		if len(snap.ParkQuestions) != 0 || snap.Counts.Completed != 1 {
			t.Fatalf("post-Y snapshot %+v refs %+v", snap.Counts, snap.ParkQuestions)
		}
		// settled R is not listed in the active-question frontier.
		// Detached copies: mutating the snapshot must not touch the engine.
		dup := parkTestCounts(e, "s")
		snap.ParkQuestions = append(snap.ParkQuestions, ParkRef{Node: "ghost"})
		_ = dup
		if again, _ := e.Snapshot("s"); len(again.ParkQuestions) != 0 {
			t.Fatalf("snapshot refs aliased the engine: %+v", again.ParkQuestions)
		}
	})
}

// TestEngineParkPublishRequiresAcceptedAttempt pins Open #1: EVERY publish —
// first contact AND the current-P branch — requires the leaf's CURRENT
// admission to have returned Start (EventStarted, n.accepted). Between C
// (which admits the continuation under a NEW token) and EventStarted the
// attempt is dispatched but not accepted, so a second P must be refused
// whole with the sequence unchanged.
func TestEngineParkPublishRequiresAcceptedAttempt(t *testing.T) {
	e := parkTestEngine(t, 2, nil)
	token := parkTestLeaf(t, e, "q", "")
	parkTestApply(t, e, parkTestEvent(EventParkPublished, "q.1", token, 1))
	parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "q.1", token, 1))
	parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "q.1", token, 1))
	parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "q.1", token, 1))
	// C with a free slot admits the continuation directly: NEW token, and
	// the attempt is dispatched but NOT accepted yet.
	v, _ := e.View("q.1")
	if v.Token == token || e.nodes["q.1"].accepted {
		t.Fatalf("continuation admission: token %d accepted %v", v.Token, e.nodes["q.1"].accepted)
	}
	// Revert oracle (Open #1): removing the n.accepted fence from
	// validateParkEvent's current-P branch lets this second P through with
	// seq+1 before EventStarted — this rejection must stand.
	parkTestReject(t, e, parkTestEvent(EventParkPublished, "q.1", v.Token, 2))
	if a := e.nodes["q.1"].park; a.Seq != 1 || a.Phase != park.PhaseResumed || !a.Charged {
		t.Fatalf("rejected P mutated the attempt: %+v", a)
	}
	parkTestApply(t, e, Event{Type: EventStarted, Node: "q.1", Token: v.Token})
	parkTestApply(t, e, parkTestEvent(EventParkPublished, "q.1", v.Token, 2))
	if a := e.nodes["q.1"].park; a.Phase != park.PhaseWaiting || a.Seq != 2 || a.QuestionToken != v.Token {
		t.Fatalf("post-Start P %+v", a)
	}
	parkTestCheckAccounting(t, e)
}
