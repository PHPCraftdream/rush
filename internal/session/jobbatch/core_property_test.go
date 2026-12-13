package jobbatch

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/park"
)

func TestCoreReSeededTreeSettlement(t *testing.T) { coreTestGenerate(t, false, NotifyEach) }

func TestCoreWeSeededAccountingClosedAndOpen(t *testing.T) {
	coreTestGenerate(t, true, NotifyEach)
	t.Run("all", func(t *testing.T) { coreTestGenerate(t, true, NotifyAll) })
}

func coreTestGenerate(t *testing.T, accounting bool, notify Notify) {
	t.Helper()
	for seed := int64(1); seed <= 32; seed++ {
		for _, global := range []int{2, 3} {
			t.Run(fmt.Sprintf("seed-%d/global-%d", seed, global), func(t *testing.T) {
				rng := rand.New(rand.NewSource(seed))
				e, err := NewEngine(Limits{MaxConcurrent: global, ByGroup: map[string]int{"a": 1, "b": 1, "": 1}, MaxDepth: 6, MaxNodes: 80})
				if err != nil {
					t.Fatal(err)
				}
				var history []Event
				var transitions []Transition
				defer func() {
					if t.Failed() {
						t.Logf("seed=%d events=%+v", seed, history)
					}
				}()
				issued := map[uint64]bool{}
				noticed := map[ID]bool{}
				apply := func(ev Event) Transition {
					history = append(history, ev)
					before := e.active
					rootStates := map[ID]State{}
					for _, root := range e.roots {
						rootStates[root.view.ID] = root.view.State
					}
					gen := map[string]uint64{}
					for g, v := range e.generation {
						gen[g] = v
					}
					group := ""
					if n := e.nodes[ev.Node]; n != nil && n.task != nil {
						group = n.task.Group
					}
					tr := coreTestApply(t, e, ev)
					transitions = append(transitions, tr)
					delta := 0
					if ev.Type == EventSettled || ev.Type == EventStartRejected {
						delta--
					}
					for _, c := range tr.Commands {
						if c.Type == CommandStartLeaf {
							delta++
							if issued[c.Token] {
								t.Fatal("token reused")
							}
							issued[c.Token] = true
						}
					}
					if e.active != before+delta {
						t.Fatal("unit event accounting")
					}
					if ev.Type == EventSettled {
						gen[group]++
					}
					if ev.Type == EventCapacityAvailable {
						gen[ev.Group]++
					}
					for _, g := range []string{"a", "b", ""} {
						if gen[g] != e.generation[g] {
							t.Fatal("generation event accounting", ev)
						}
					}
					settled := map[ID]Summary{}
					if notify == NotifyAll {
						for _, summary := range tr.SettledRoots {
							if summary.Sequence != tr.Sequence || rootStates[summary.Root].Terminal() || !e.nodes[summary.Root].view.State.Terminal() {
								t.Fatal("root settlement transition", summary, tr)
							}
							settled[summary.Root] = summary
						}
						if len(tr.Notices) != len(settled) {
							t.Fatal("root notice/settlement count", tr)
						}
						for _, root := range e.roots {
							if !rootStates[root.view.ID].Terminal() && root.view.State.Terminal() {
								if _, ok := settled[root.view.ID]; !ok {
									t.Fatal("missing root settlement", root.view.ID, tr)
								}
							}
						}
					}
					for _, notice := range tr.Notices {
						if notify == NotifyAll {
							summary, ok := settled[notice.Node]
							if !ok || notice.Node != notice.Root || notice.Kind != KindRoot || notice.State != summary.State || notice.Counts != summary.Counts || rootStates[notice.Node].Terminal() {
								t.Fatal("notice not exactly newly settled root", notice, tr)
							}
						}
						if noticed[notice.Node] {
							t.Fatal("repeat notice")
						}
						noticed[notice.Node] = true
					}
					if global == 3 && !e.closing {
						for _, n := range e.nodes {
							if n.task != nil && coreTestClausesWithoutGlobal(e, n) {
								t.Fatal("eligible work left")
							}
						}
					}
					return tr
				}
				rootSpec := func(items ...Spec) Spec {
					s := coreTestBatch(ModeParallel, 0, items...)
					s.Batch.Notify = notify
					return s
				}
				groups := []string{"a", "b", ""}
				var spec func(int) Spec
				spec = func(depth int) Spec {
					if depth >= 3 || rng.Intn(3) != 0 {
						return coreTestTask(groups[rng.Intn(3)])
					}
					mode := ModeParallel
					cap := 0
					if rng.Intn(2) == 0 {
						mode = ModeSequential
						cap = rng.Intn(2)
					}
					s := coreTestBatch(mode, cap)
					if mode == ModeSequential && rng.Intn(2) == 0 {
						s.Batch.OnFail = OnFailContinue
					}
					for i := 0; i < rng.Intn(3); i++ {
						s.Batch.Items = append(s.Batch.Items, spec(depth+1))
					}
					return s
				}
				// Force every reject reason and both control results in every seed.
				for i, reason := range []RejectReason{RejectCapacity, RejectFailure, RejectCancelled} {
					root := ID(fmt.Sprintf("probe%d", i))
					tr := apply(Event{Type: EventSubmit, Root: root, Spec: rootSpec(coreTestTask("a"))})
					c := tr.Commands[0]
					code := ""
					if reason != RejectCapacity {
						code = CodeStartFailed
					}
					if reason == RejectCancelled {
						apply(Event{Type: EventStopRequested, Node: c.Node})
						apply(Event{Type: EventControlReported, Node: c.Node, Token: c.Token, Op: ControlOpStop, Code: CodeStopTimeout})
						apply(Event{Type: EventStopRequested, Node: c.Node})
						apply(Event{Type: EventControlReported, Node: c.Node, Token: c.Token, Op: ControlOpStop})
					}
					apply(Event{Type: EventStartRejected, Node: c.Node, Token: c.Token, Reason: reason, Code: code})
					if reason == RejectCapacity {
						apply(Event{Type: EventStopRequested, Node: c.Node})
						apply(Event{Type: EventCapacityAvailable, Group: "a"})
					}
				}
				// A closed profile admits all three groups; an open one leaves only global blocked.
				for i, g := range groups {
					apply(Event{Type: EventSubmit, Root: ID(fmt.Sprintf("base%d", i)), Spec: rootSpec(coreTestTask(g))})
				}
				if global == 2 {
					n := e.nodes["base2.1"]
					if n.view.State != StatePending || e.groups[""] != 0 || e.active != 2 || !coreTestClausesWithoutGlobal(e, n) {
						t.Fatal("missing independent global block")
					}
				}
				if notify == NotifyAll {
					apply(Event{Type: EventAdd, Parent: "base0", Items: []Spec{coreTestTask("a")}})
					n := e.nodes["base0.1"]
					apply(Event{Type: EventStarted, Node: n.view.ID, Token: n.view.Token})
					apply(Event{Type: EventDeadlineExpired, Node: n.view.ID, Token: n.view.Token})
				}
				for i := 0; i < 4; i++ {
					apply(Event{Type: EventSubmit, Root: ID(fmt.Sprintf("tree%d", i)), Spec: rootSpec(spec(1), spec(1), spec(1))})
				}
				for step := 0; step < 180; step++ {
					var live []*treeNode
					for _, root := range e.roots {
						var walk func(*treeNode)
						walk = func(n *treeNode) {
							if !n.view.State.Terminal() {
								live = append(live, n)
							}
							for _, c := range n.children {
								walk(c)
							}
						}
						walk(root)
					}
					if len(live) == 0 {
						break
					}
					n := live[rng.Intn(len(live))]
					switch rng.Intn(7) {
					case 0:
						apply(Event{Type: EventStopRequested, Node: n.view.ID})
					case 1:
						apply(Event{Type: EventCapacityAvailable, Group: groups[rng.Intn(3)]})
					case 2:
						if n.task == nil && n.view.Cause == CauseNone && e.nodeCount(e.nodes[n.view.Root]) < 70 && n.depth < 5 {
							apply(Event{Type: EventAdd, Parent: n.view.ID, Items: []Spec{spec(n.depth)}})
						}
					default:
						if n.task == nil || !n.view.State.Active() {
							continue
						}
						token := n.view.Token
						if n.view.Control == ControlPending {
							codes := []string{"", CodeStopFailed, CodeStopPanic, CodeStopTimeout}
							apply(Event{Type: EventControlReported, Node: n.view.ID, Token: token, Op: ControlOpStop, Code: codes[rng.Intn(len(codes))]})
						} else if !n.accepted {
							if rng.Intn(2) == 0 {
								apply(Event{Type: EventStarted, Node: n.view.ID, Token: token})
							} else {
								reason := RejectCapacity
								code := ""
								if rng.Intn(2) == 0 {
									reason = RejectFailure
									code = CodeStartFailed
								}
								if n.view.Cause != CauseNone && rng.Intn(2) == 0 {
									reason = RejectCancelled
									code = CodeStartFailed
								}
								apply(Event{Type: EventStartRejected, Node: n.view.ID, Token: token, Reason: reason, Code: code})
							}
						} else if accounting && rng.Intn(3) == 0 {
							apply(Event{Type: EventDeadlineExpired, Node: n.view.ID, Token: token})
						} else {
							states := []State{StateCompleted, StateFailed, StateCancelled, StateTimedOut, StateInterrupted}
							apply(Event{Type: EventSettled, Node: n.view.ID, Token: token, Result: Result{State: states[rng.Intn(len(states))]}})
						}
					}
				}
				apply(Event{Type: EventHostClosing})
				for _, root := range e.roots {
					var drain func(*treeNode)
					drain = func(n *treeNode) {
						if n.task == nil {
							for _, c := range n.children {
								drain(c)
							}
							return
						}
						if n.view.State.Terminal() {
							return
						}
						if n.accepted {
							apply(Event{Type: EventSettled, Node: n.view.ID, Token: n.view.Token, Result: Result{State: StateCompleted}})
						} else {
							apply(Event{Type: EventStartRejected, Node: n.view.ID, Token: n.view.Token, Reason: RejectCancelled, Code: CodeStartFailed})
						}
					}
					drain(root)
				}
				if !e.final || e.active != 0 {
					t.Fatal("incomplete drain")
				}
				for _, root := range e.roots {
					if !noticed[root.view.ID] {
						t.Fatal("missing root notice")
					}
				}
				// Same transferred event values replay identically, including the final boundary.
				replay, err := NewEngine(e.limits)
				if err != nil {
					t.Fatal(err)
				}
				for i, ev := range history {
					tr, err := replay.Apply(ev)
					if err != nil {
						t.Fatal("replay", err)
					}
					coreTestInvariant(t, replay, tr)
					if !reflect.DeepEqual(tr, transitions[i]) {
						t.Fatalf("transition mismatch index=%d event=%+v\ngot=%+v\nwant=%+v", i, ev, tr, transitions[i])
					}
				}
				for _, root := range e.roots {
					a, _ := e.Snapshot(root.view.ID)
					b, _ := replay.Snapshot(root.view.ID)
					if !reflect.DeepEqual(a, b) {
						t.Fatal("nondeterminism")
					}
				}
			})
		}
	}
}

// PARK lane engine fixtures (joint plan #263 row E, resume design §1 L1–L10).
// The suite is engine-only: the Runner has no park intake, so every edge is
// driven through Engine.Apply exactly as the future owner projection will.

func parkTestEngine(t *testing.T, cap int, groups map[string]int) *Engine {
	t.Helper()
	e, err := NewEngine(Limits{MaxConcurrent: cap, ByGroup: groups, MaxDepth: 8, MaxNodes: 100})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// parkTestLeaf submits a single-leaf root, lets it start and returns the
// leaf's admission token.
func parkTestLeaf(t *testing.T, e *Engine, root ID, group string) uint64 {
	t.Helper()
	spec := Spec{Batch: &BatchSpec{Mode: ModeParallel, Notify: NotifyAll, Items: []Spec{{Task: &TaskSpec{Kind: "controlled", Group: group}}}}}
	coreTestApply(t, e, Event{Type: EventSubmit, Root: root, Spec: spec})
	parkTestCheckLiveStates(t, e)
	v, ok := e.View(ID(root + ".1"))
	if !ok {
		t.Fatalf("leaf %s.1 missing", root)
	}
	if v.State == StateStarting {
		parkTestApply(t, e, Event{Type: EventStarted, Node: v.ID, Token: v.Token})
	}
	return v.Token
}

func parkTestEvent(typ EventType, node ID, token uint64, seq uint64) Event {
	return Event{Type: typ, Node: node, Token: token, Seq: seq}
}

func parkTestCheckLiveStates(t *testing.T, e *Engine) {
	t.Helper()
	want, pending := 0, 0
	for _, n := range e.nodes {
		if n.task != nil && !n.view.State.Terminal() &&
			(n.parkResume || (n.park != nil && (!n.park.Phase.Disposition() || n.park.Charged))) {
			want++
		}
		if n.parkResume && n.park != nil && n.park.Phase == park.PhaseAnswered {
			pending++
		}
	}
	if e.liveParkStates != want {
		t.Fatalf("live park-state count %d, recomputed %d", e.liveParkStates, want)
	}
	if e.pendingResumeCount != pending {
		t.Fatalf("pending resume count %d, recomputed %d", e.pendingResumeCount, pending)
	}
}

// parkTestApply applies an accepted park/legacy event and re-checks the
// park-aware accounting invariant: a leaf counts toward the global and
// group unit ledgers exactly while it is active AND charged (uncharged
// parked leaves returned their unit at Y).
func parkTestApply(t *testing.T, e *Engine, ev Event) Transition {
	t.Helper()
	tr, err := e.Apply(ev)
	if err != nil {
		t.Fatalf("event %+v: %v", ev, err)
	}
	parkTestCheckAccounting(t, e)
	parkTestCheckLiveStates(t, e)
	return tr
}

func parkTestReject(t *testing.T, e *Engine, ev Event) {
	t.Helper()
	coreTestReject(t, e, ev, ErrInvalidEvent)
	parkTestCheckAccounting(t, e)
	parkTestCheckLiveStates(t, e)
}

func parkTestCheckAccounting(t *testing.T, e *Engine) {
	t.Helper()
	active := 0
	groups := map[string]int{}
	for _, n := range e.nodes {
		if n.task == nil {
			continue
		}
		charged := n.park == nil || n.park.Charged
		if n.view.State.Active() && charged {
			active++
			groups[n.task.Group]++
		}
	}
	if active != e.active || active > e.limits.MaxConcurrent {
		t.Fatalf("park accounting: active %d want %d", e.active, active)
	}
	for g, want := range groups {
		if e.groups[g] != want {
			t.Fatalf("park group accounting %q: %d want %d", g, e.groups[g], want)
		}
		if cap, ok := e.limits.ByGroup[g]; ok && want > cap {
			t.Fatalf("park group cap %q", g)
		}
	}
}

func parkTestCounts(e *Engine, id ID) Counts {
	n := e.nodes[id]
	return e.counts(n)
}

// TestEngineResumeTransitionTable walks the L-table through the real engine:
// first-cause disposition, stale/duplicate fencing (L10), Y-only release,
// A-before-Y, C reservation under the normal gates, sequence allocation and
// the immutable park delta carried on the Transition. Every rejected case
// doubles as the RC-E-Edges revert oracle: removing or inverting the gated
// predicate/effect named in the case fails that case.
func TestEngineResumeTransitionTable(t *testing.T) {
	t.Run("publish-requires-charge-and-start", func(t *testing.T) {
		// RC-E-Edges: publish without a charge / before Start is refused.
		e := parkTestEngine(t, 1, nil)
		coreTestApply(t, e, Event{Type: EventSubmit, Root: "a", Spec: Spec{Batch: &BatchSpec{Mode: ModeParallel, Items: []Spec{{Task: &TaskSpec{Kind: "controlled"}}}}}})
		v, _ := e.View("a.1")
		parkTestReject(t, e, parkTestEvent(EventParkPublished, "a.1", v.Token, 1))
	})
	t.Run("stale-token-refused", func(t *testing.T) {
		// L10: a token that is not the leaf's admission token never applies.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestReject(t, e, parkTestEvent(EventParkPublished, "a.1", token+1, 1))
		if _, ok := parkAttemptOf(e.nodes["a.1"]); ok {
			t.Fatal("rejected publish created an attempt")
		}
	})
	t.Run("publish-seq-one-delta", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		tr := parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		if len(tr.Park) != 1 || tr.Park[0].Kind != string(EventParkPublished) || tr.Park[0].Seq != 1 || tr.Park[0].Phase != park.PhaseWaiting {
			t.Fatalf("park delta %+v", tr.Park)
		}
		if e.active != 1 || len(tr.Commands) != 0 {
			t.Fatalf("publish moved capacity or dispatched: active=%d cmds=%d", e.active, len(tr.Commands))
		}
		counts := parkTestCounts(e, "a")
		if counts.WaitingForAnswer != 1 || counts.ParkedCharged != 1 || counts.Active != 1 {
			t.Fatalf("counts %+v", counts)
		}
	})
	t.Run("no-second-question-while-unresolved", func(t *testing.T) {
		// L4: a NEXT publish while W is a stale input (RC-E-Edges). An exact
		// replay of the accepted publish is an idempotent no-op (L10/f2):
		// accepted, nothing applied, no second delta.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		first := parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		dup := parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		if len(dup.Park) != 0 {
			t.Fatalf("duplicate publish applied a delta: %+v", dup.Park)
		}
		if a := e.nodes["a.1"].park; a.Seq != first.Park[0].Seq || a.Phase != park.PhaseWaiting {
			t.Fatalf("duplicate publish mutated the attempt: %+v", a)
		}
		parkTestReject(t, e, parkTestEvent(EventParkPublished, "a.1", token, 2))
	})
	t.Run("input-without-attempt-refused", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestReject(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		parkTestReject(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		parkTestReject(t, e, parkTestEvent(EventQuestionExpired, "a.1", token, 1))
	})
	t.Run("a-before-y-no-release-no-admission", func(t *testing.T) {
		// L5: A1 commits bytes while the driver unwinds; it releases no unit
		// (RC-E-Edges: release at P or A fails this case) and admits nothing.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		tr := parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		if e.active != 1 || len(tr.Commands) != 0 || len(tr.Park) != 1 || tr.Park[0].Phase != park.PhaseAnswered {
			t.Fatalf("A1 edge effect: active=%d cmds=%d park=%+v", e.active, len(tr.Commands), tr.Park)
		}
		if c := parkTestCounts(e, "a"); c.AnsweredNotConsumed != 1 || c.ParkedCharged != 1 {
			t.Fatalf("counts %+v", c)
		}
	})
	t.Run("consume-before-y-refused", func(t *testing.T) {
		// C only after confirmed quiescence (RC-E-Edges revert oracle).
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		parkTestReject(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1))
	})
	t.Run("ack-releases-unit-exactly-once", func(t *testing.T) {
		// Y-only release: P and A leave the unit; Y returns it once; a
		// duplicate ack is stale (L10) and releases nothing further.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		if e.active != 0 {
			t.Fatalf("Y did not release: active=%d", e.active)
		}
		if c := parkTestCounts(e, "a"); c.ParkedCharged != 0 || c.WaitingForAnswer != 1 || c.Active != 1 {
			t.Fatalf("counts %+v", c)
		}
		// L10/f2 idempotency: a duplicate ack is a true no-op — accepted,
		// no delta, no second release.
		dup := parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		if len(dup.Park) != 0 || e.active != 0 {
			t.Fatalf("duplicate Y applied/released: park=%+v active=%d", dup.Park, e.active)
		}
	})
	t.Run("consume-reacquires-under-won-gates", func(t *testing.T) {
		// C is a pure admission request (f1): the ordinary admit loop is the
		// one ordered scheduler, so with capacity free the SAME transition
		// carries the R delta, a fresh admission token and the attempt
		// increment; the Start dispatch follows that commit.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		for _, ev := range []Event{
			parkTestEvent(EventParkPublished, "a.1", token, 1),
			parkTestEvent(EventParkAcknowledged, "a.1", token, 1),
			parkTestEvent(EventAnswerAccepted, "a.1", token, 1),
		} {
			parkTestApply(t, e, ev)
		}
		tr := parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1))
		if e.active != 1 || tr.Park[0].Phase != park.PhaseResumed {
			t.Fatalf("C edge: active=%d park=%+v", e.active, tr.Park)
		}
		v, _ := e.View("a.1")
		if v.Attempts != 2 || v.Token == token {
			t.Fatalf("resume admission identity: %+v", v)
		}
		// Prove the original question's P/Y/A1/C inputs stay inert after C,
		// although the continuation has a different live admission token.
		before := e.sequence
		for _, typ := range []EventType{EventParkPublished, EventParkAcknowledged, EventAnswerAccepted, EventAnswerConsumed} {
			parkTestZeroTransition(t, e, parkTestApply(t, e, parkTestEvent(typ, "a.1", token, 1)), before, "post-C original-question replay")
		}
		if got, _ := e.View("a.1"); got.Token == token || got.Attempts != 2 || e.active != 1 {
			t.Fatalf("original-question replay changed continuation: view=%+v active=%d", got, e.active)
		}
		if a := e.nodes["a.1"].park; a.Phase != park.PhaseResumed || !a.Charged || a.QuestionToken != token {
			t.Fatalf("replay changed Q/R state: %+v", a)
		}
		// A duplicate C with the current continuation token is rejected; it
		// cannot masquerade as replay of the original question.
		parkTestReject(t, e, parkTestEvent(EventAnswerConsumed, "a.1", e.nodes["a.1"].view.Token, 1))
	})
	t.Run("next-publish-keeps-old-receipt-immutable", func(t *testing.T) {
		// L7: sequence +1 on the resumed attempt; the earlier Transition's
		// park delta stays byte-identical across the delayed commit.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		first := parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1))
		resumed, _ := e.View("a.1") // the continuation admission re-armed a fresh token
		// The continuation's Start must be ACCEPTED before the next publish
		// (production trace: a P can only come from a started driver).
		parkTestApply(t, e, Event{Type: EventStarted, Node: "a.1", Token: resumed.Token})
		second := parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", resumed.Token, 2))
		if second.Park[0].Seq != 2 || second.Park[0].Phase != park.PhaseWaiting {
			t.Fatalf("next publish delta %+v", second.Park)
		}
		if len(first.Park) != 1 || first.Park[0].Seq != 1 || first.Park[0].Phase != park.PhaseWaiting {
			t.Fatalf("earliest park delta mutated: %+v", first.Park)
		}
	})
	t.Run("capacity-refusal-keeps-a", func(t *testing.T) {
		// f1: C never charges or dispatches by itself. With the unit held by
		// fairly-admitted fresh work the resume is DEFERRED: the event is
		// accepted, A stays, the attempt counter never moves, and the same
		// ordered scheduler admits the continuation the moment the unit is
		// returned — after the settle that freed it, never ahead of it.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		bToken := parkTestLeaf(t, e, "b", "") // queued new work won the freed unit fairly
		before := e.nodes["a.1"].view.Attempts
		tr := parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1))
		if len(tr.Park) != 0 || len(tr.Commands) != 0 || e.nodes["a.1"].view.Attempts != before ||
			e.nodes["a.1"].park.Phase != park.PhaseAnswered || !e.nodes["a.1"].parkResume {
			t.Fatalf("deferred resume moved state: park=%+v cmds=%+v", tr.Park, tr.Commands)
		}
		// The ordered admit loop admits the continuation only after b settled.
		tr = parkTestApply(t, e, Event{Type: EventSettled, Node: "b.1", Token: bToken, Result: Result{State: StateCompleted}})
		if len(tr.Commands) != 1 || tr.Commands[0].Node != "a.1" {
			t.Fatalf("continuation dispatch %+v", tr.Commands)
		}
		if a := e.nodes["a.1"].park; a.Phase != park.PhaseResumed || !a.Charged || a.Token != e.nodes["a.1"].view.Token || a.QuestionToken != token {
			t.Fatalf("resume attempt %+v", a)
		}
		if e.nodes["a.1"].view.Attempts != before+1 {
			t.Fatalf("attempt increment at admission: %d", e.nodes["a.1"].view.Attempts)
		}
	})
	t.Run("expire-after-y-settles-once", func(t *testing.T) {
		// L8: unanswered expiry of a returned unit settles the leaf
		// timed_out with the question cause, exactly one root settlement.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		tr := parkTestApply(t, e, parkTestEvent(EventQuestionExpired, "a.1", token, 1))
		v, _ := e.View("a.1")
		if !v.State.Terminal() || v.State != StateTimedOut || v.Cause != CauseTimeout || v.Outcome.Code != "question_expired" {
			t.Fatalf("expired leaf %+v", v)
		}
		if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].Counts.TimedOut != 1 {
			t.Fatalf("root settlement %+v", tr.SettledRoots)
		}
		if len(tr.Notices) != 1 || tr.Notices[0].Kind != KindRoot {
			t.Fatalf("notices %+v", tr.Notices)
		}
	})
	t.Run("expire-before-y-holds-containment", func(t *testing.T) {
		// L9: the disposition is recorded but an unconfirmed driver/claim
		// keeps the unit; only the containment ack returns it and settles.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventQuestionExpired, "a.1", token, 1))
		v, _ := e.View("a.1")
		if v.State.Terminal() || e.active != 1 || e.nodes["a.1"].park.Phase != park.PhaseExpired {
			t.Fatalf("containment hold broken: state=%s active=%d phase=%s", v.State, e.active, e.nodes["a.1"].park.Phase)
		}
		tr := parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		if e.active != 0 {
			t.Fatalf("containment ack did not release: %d", e.active)
		}
		if v, _ := e.View("a.1"); v.State != StateTimedOut {
			t.Fatalf("ack settle state %s", v.State)
		}
		if len(tr.SettledRoots) != 1 {
			t.Fatalf("settlements %+v", tr.SettledRoots)
		}
	})
	t.Run("resume-cannot-expire-or-reanswer", func(t *testing.T) {
		// L7/L10: a resumed continuation answers no expiry and no duplicate.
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
		for _, typ := range []EventType{EventParkPublished, EventParkAcknowledged, EventAnswerAccepted, EventAnswerConsumed, EventQuestionExpired} {
			parkTestReject(t, e, parkTestEvent(typ, "a.1", resumed.Token, 1))
		}
	})
	t.Run("terminal-input-refused", func(t *testing.T) {
		// L10: a settled leaf takes no park input of any kind.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		coreTestFinish(t, e, "a.1", StateCompleted)
		coreTestReject(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1), ErrTerminal) // L10: typed ErrTerminal, no state change.
		coreTestReject(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1), ErrTerminal)
		coreTestReject(t, e, parkTestEvent(EventQuestionExpired, "a.1", token, 1), ErrTerminal)
	})
	t.Run("publish-after-stop-intent-refused", func(t *testing.T) {
		// L9: no new question after a stop intent latched a cause.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		coreTestApply(t, e, Event{Type: EventStopRequested, Node: "a.1"})
		parkTestReject(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
	})
	t.Run("ordinary-settle-of-uncharged-parked-leaf-records-k", func(t *testing.T) {
		// L8: an ordinary EventSettled of a post-Y uncharged W/A leaf must
		// leave the FINAL phase on the node: stale W/A never survives a
		// terminal leaf, the K delta rides the transition once, and the
		// charge mirror stays aligned with the ledger.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		if a := e.nodes["a.1"].park; a.Charged || !a.Quiesced || a.Phase != park.PhaseWaiting {
			t.Fatalf("pre-settle attempt %+v", a)
		}
		tr := parkTestApply(t, e, Event{Type: EventSettled, Node: "a.1", Token: token, Result: Result{State: StateCompleted}})
		if len(tr.Park) != 1 || tr.Park[0].Phase != park.PhaseCancelled || tr.Park[0].Seq != 1 {
			t.Fatalf("park delta %+v", tr.Park)
		}
		if a := e.nodes["a.1"].park; a.Phase != park.PhaseCancelled || a.Charged || !a.Quiesced {
			t.Fatalf("stale phase survived terminal: %+v", a)
		}
		if v, _ := e.View("a.1"); !v.State.Terminal() || v.State != StateCompleted {
			t.Fatalf("leaf state %+v", v.State)
		}
		if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].State != StateCompleted {
			t.Fatalf("root settlement %+v", tr.SettledRoots)
		}
	})
	t.Run("stop-of-quiesced-parked-subtree-settles-directly", func(t *testing.T) {
		// L9/B5: stop of a parked-only, already-quiesced subtree settles in
		// ONE projection — K before the cause terminal, no Cancelling hop,
		// no stop command, exactly one root settlement.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		tr := parkTestApply(t, e, Event{Type: EventStopRequested, Node: "a"})
		if len(tr.Commands) != 0 {
			t.Fatalf("stop of quiesced parked subtree dispatched: %+v", tr.Commands)
		}
		if len(tr.Park) != 1 || tr.Park[0].Phase != park.PhaseCancelled {
			t.Fatalf("park delta %+v", tr.Park)
		}
		if v, _ := e.View("a.1"); !v.State.Terminal() || v.State != StateCancelled || v.Cause != CauseStop {
			t.Fatalf("leaf %+v", v)
		}
		if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].State != StateCancelled {
			t.Fatalf("root settlement %+v", tr.SettledRoots)
		}
		if len(tr.Notices) != 1 || tr.Notices[0].Kind != KindRoot {
			t.Fatalf("notices %+v", tr.Notices)
		}
		if e.active != 0 {
			t.Fatalf("quiesced leaf held a unit: %d", e.active)
		}
	})
	t.Run("cancel-after-consume-preserves-r-receipt", func(t *testing.T) {
		// L7/L8: stop after C cancels the running CONTINUATION; the R phase
		// and its consumed receipt are never rewritten to K. The unit comes
		// back only through the containment Y, and the later terminal report
		// still leaves R standing.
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
		resumed, _ := e.View("a.1") // the continuation admission's fresh token
		parkTestApply(t, e, Event{Type: EventStarted, Node: "a.1", Token: resumed.Token})
		tr := parkTestApply(t, e, Event{Type: EventStopRequested, Node: "a.1"})
		if len(tr.Park) != 0 || len(tr.Commands) != 1 {
			t.Fatalf("stop after C: park=%+v cmds=%+v", tr.Park, tr.Commands)
		}
		if a := e.nodes["a.1"].park; a.Phase != park.PhaseResumed || !a.Charged {
			t.Fatalf("R receipt rewritten: %+v", a)
		}
		if v, _ := e.View("a.1"); v.State != StateCancelling {
			t.Fatalf("continuation state %s", v.State)
		}
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", resumed.Token, 1))
		if e.active != 0 {
			t.Fatalf("containment ack did not release: %d", e.active)
		}
		// Round 4: the containment Y under the latched stop settles the
		// uncharged, quiesced leaf DIRECTLY to the cause state (L9/B5) —
		// no extra stop command, no Cancelling wait — while the R receipt
		// and its phase stand (L7/L8) and validate as an attempt image.
		if a := e.nodes["a.1"].park; a.Phase != park.PhaseResumed || a.Charged || !a.Quiesced {
			t.Fatalf("R receipt mutated by ack: %+v", a)
		}
		img := park.ImageOf(*e.nodes["a.1"].park, "a", "a.1")
		if err := park.ValidateImage(img); err != nil {
			t.Fatalf("settled R image invalid: %v", err)
		}
		if v, _ := e.View("a.1"); !v.State.Terminal() || v.State != StateCancelled || v.Cause != CauseStop {
			t.Fatalf("leaf state %s", v.State)
		}
		// The leaf is already terminal: a later report is stale, typed
		// ErrTerminal, no state change.
		coreTestReject(t, e, Event{Type: EventSettled, Node: "a.1", Token: resumed.Token, Result: Result{State: StateCompleted}}, ErrTerminal)
	})
	t.Run("exact-replays-return-zero-transitions", func(t *testing.T) {
		// Finding 1: an idempotent park replay is accepted but applies a
		// ZERO Transition — no sequence advance, no park delta, no changed
		// views, no commands, no notices, no settlement, no settle/admit
		// pass. Y's redelivery is a no-op ONLY after its quiesced release;
		// on a charged R the same input is a LIVE containment ack.
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		before := e.sequence
		parkTestZeroTransition(t, e, parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1)), before, "P replay")
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		before = e.sequence
		parkTestZeroTransition(t, e, parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1)), before, "Y replay after quiesced release")
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		before = e.sequence
		parkTestZeroTransition(t, e, parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1)), before, "A1 replay")
		parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1))
		before = e.sequence
		parkTestZeroTransition(t, e, parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1)), before, "C replay")
		if a := e.nodes["a.1"].park; a.Phase != park.PhaseResumed || !a.Charged || a.Quiesced {
			t.Fatalf("replays mutated the resumed attempt: %+v", a)
		}
		if v, _ := e.View("a.1"); v.Attempts != 2 || e.active != 1 {
			t.Fatalf("replay re-admitted: attempts=%d active=%d", v.Attempts, e.active)
		}
		if e.nodes["a.1"].parkResume {
			t.Fatal("replay re-armed the pending continuation admission")
		}
	})
	t.Run("settled-continuation-yields-valid-r-image", func(t *testing.T) {
		// Finding 3: the physical settlement of the resumed continuation
		// confirms its exit: the R receipt stands, the unit is mirrored as
		// released (uncharged AND quiesced — ValidateImage-clean), the
		// pending continuation admission is cleared and the ledger matches.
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
		resumed, _ := e.View("a.1") // the continuation admission's fresh token
		parkTestApply(t, e, Event{Type: EventStarted, Node: "a.1", Token: resumed.Token})
		tr := parkTestApply(t, e, Event{Type: EventSettled, Node: "a.1", Token: resumed.Token, Result: Result{State: StateCompleted}})
		if len(tr.Park) != 1 || tr.Park[0].Kind != string(EventSettled) || tr.Park[0].Phase != park.PhaseResumed {
			t.Fatalf("settlement must carry exactly the settled R mirror delta: %+v", tr.Park)
		}
		a := *e.nodes["a.1"].park
		if a.Phase != park.PhaseResumed || a.Charged || !a.Quiesced || a.Token != resumed.Token || a.QuestionToken != token || a.Seq != 1 {
			t.Fatalf("settled R image state: %+v", a)
		}
		if err := park.ValidateImage(park.ImageOf(a, "a", "a.1")); err != nil {
			t.Fatalf("settled R image invalid: %v", err)
		}
		if e.nodes["a.1"].parkResume {
			t.Fatal("settled continuation left a pending admission")
		}
		if e.active != 0 {
			t.Fatalf("ledger not released: %d", e.active)
		}
		if v, _ := e.View("a.1"); !v.State.Terminal() || v.State != StateCompleted || v.Attempts != 2 {
			t.Fatalf("settled continuation leaf: %+v", v)
		}
	})
}

// parkTestZeroTransition pins the finding-1 no-op contract: a replayed park
// edge is accepted but applies NOTHING — zero sequence, no sequence advance
// on the engine, no park delta, changed views, commands, notices or
// settlement rows.
func parkTestZeroTransition(t *testing.T, e *Engine, tr Transition, before uint64, what string) {
	t.Helper()
	if tr.Sequence != 0 || len(tr.Park) != 0 || len(tr.Changed) != 0 || len(tr.Commands) != 0 || len(tr.Notices) != 0 || len(tr.SettledRoots) != 0 {
		t.Fatalf("%s applied a transition: %+v", what, tr)
	}
	if e.sequence != before {
		t.Fatalf("%s advanced the sequence: %d -> %d", what, before, e.sequence)
	}
}
