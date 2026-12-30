package jobbatch

import (
	"testing"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch/park"
)

func coreTestClausesWithoutGlobal(e *Engine, n *treeNode) bool {
	if n.task == nil || n.view.State != StatePending || n.view.Cause != CauseNone || e.closing {
		return false
	}
	active := map[string]int{}
	for _, leaf := range e.nodes {
		if leaf.task != nil && leaf.view.State.Active() {
			active[leaf.view.Group]++
		}
	}
	if cap, ok := e.limits.ByGroup[n.view.Group]; ok && active[n.view.Group] >= cap {
		return false
	}
	if gen, ok := e.blocked[n.view.Group]; ok && gen == e.generation[n.view.Group] {
		return false
	}
	child := n
	for p := n.parent; p != nil; p = p.parent {
		if p.released || p.view.State.Terminal() || p.view.Cause != CauseNone {
			return false
		}
		if p.view.Mode == ModeSequential {
			for _, sibling := range p.children {
				if !sibling.view.State.Terminal() {
					if sibling != child {
						return false
					}
					break
				}
			}
		}
		if p.view.MaxParallel > 0 {
			count := 0
			var walk func(*treeNode)
			walk = func(x *treeNode) {
				if x.task != nil && x.view.State.Active() {
					count++
				}
				for _, c := range x.children {
					walk(c)
				}
			}
			walk(p)
			if count >= p.view.MaxParallel {
				return false
			}
		}
		child = p
	}
	return true
}

func TestCoreE5SettledBeforeLateCapacityRefusal(t *testing.T) {
	e := coreTestEngine(t, 2)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("g"), coreTestTask("g")))
	old, _ := e.View("R.2")
	coreTestFinish(t, e, "R.1", StateCompleted)
	tr := coreTestApply(t, e, Event{Type: EventStartRejected, Node: old.ID, Token: old.Token, Reason: RejectCapacity})
	if len(tr.Commands) != 1 || tr.Commands[0].Node != old.ID || tr.Commands[0].Token <= old.Token {
		t.Fatal("lost settlement wake", tr)
	}
	retry := tr.Commands[0].Token
	tr = coreTestApply(t, e, Event{Type: EventStartRejected, Node: old.ID, Token: retry, Reason: RejectCapacity})
	if len(tr.Commands) != 0 {
		t.Fatal("no-signal refusal spun", tr)
	}
	v, _ := e.View(old.ID)
	if v.State != StatePending || v.Attempts != 2 || e.active != 0 || e.generation["g"] != 1 {
		t.Fatal(v)
	}
	tr = coreTestApply(t, e, Event{Type: EventCapacityAvailable, Group: "other"})
	if len(tr.Commands) != 0 {
		t.Fatal("unrelated signal unblocked group", tr)
	}
	coreTestReject(t, e, Event{Type: EventStartRejected, Node: old.ID, Token: old.Token, Reason: RejectCapacity}, ErrInvalidEvent)
}

func TestCoreE2NestedSequentialOrdering(t *testing.T) {
	e := coreTestEngine(t, 4)
	tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeSequential, 0, coreTestBatch(ModeSequential, 0, coreTestTask(""), coreTestTask("")), coreTestTask("")))
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "R.1.1" {
		t.Fatal(tr)
	}
	tr = coreTestFinish(t, e, "R.1.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "R.1.2" {
		t.Fatal(tr)
	}
	v, _ := e.View("R.2")
	if v.State != StatePending {
		t.Fatal(v)
	}
	tr = coreTestFinish(t, e, "R.1.2", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "R.2" {
		t.Fatal(tr)
	}
	nested, _ := e.View("R.1")
	if nested.State != StateCompleted {
		t.Fatal(nested)
	}
	coreTestFinish(t, e, "R.2", StateCompleted)
}

func TestCoreE2PositiveParallelAncestorCap(t *testing.T) {
	e := coreTestEngine(t, 5)
	tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 2, coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask(""), coreTestTask("")), coreTestTask("")))
	if len(tr.Commands) != 2 || e.active != 2 {
		t.Fatal(tr)
	}
	coreTestApply(t, e, Event{Type: EventStopRequested, Node: "R.1.1"})
	v, _ := e.View("R.1.3")
	if v.State != StatePending {
		t.Fatal(v)
	}
	tr = coreTestFinish(t, e, "R.1.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "R.1.3" || e.active != 2 {
		t.Fatal(tr)
	}
	tr = coreTestFinish(t, e, "R.1.2", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "R.2" || e.active != 2 {
		t.Fatal(tr)
	}
}

func TestCoreE4NoGroupHeadOfLineBlockage(t *testing.T) {
	e := coreTestEngine(t, 2)
	tr := coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("g")))
	coreTestApply(t, e, Event{Type: EventStartRejected, Node: "A.1", Token: tr.Commands[0].Token, Reason: RejectCapacity})
	tr = coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask("g"), coreTestTask("h")))
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "B.2" {
		t.Fatal(tr)
	}
	for _, id := range []ID{"A.1", "B.1"} {
		v, _ := e.View(id)
		if v.State != StatePending {
			t.Fatal(v)
		}
	}
}

func TestCoreNoticeCancelledSoleDirectTask(t *testing.T) {
	e := coreTestEngine(t, 1)
	coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	tr := coreTestApply(t, e, Event{Type: EventStopRequested, Node: "R.1"})
	coreTestWantNotices(t, tr, "R")
	if tr.Notices[0].State != StateCancelled || tr.Notices[0].Cause != CauseNone || tr.Notices[0].Counts.Cancelled != 1 {
		t.Fatal(tr)
	}
}

// Sequential wake mapping: every direct child of a sequential parent is a
// sibling-graph item, so a named need consumer after an anonymous or nested
// sibling sits at graph index 2+ while logicMembers only holds logic-bearing
// leaves. An implementation that indexes logicMembers with graph indices
// dereferences members[2] — out of range, panicking on the very first wake
// below. The correct memberAt/itemAt mapping skips anonymous items and also
// wakes through an interposed skip decision (K.4 rides f's skip, not K.2's
// settle order edge).
func TestCoreSequentialWakeMapsGraphItemsAcrossAnonymousAndNestedSiblings(t *testing.T) {
	e := coreTestEngine(t, 4)
	coreTestSubmit(t, e, "S", coreTestBatch(ModeSequential, 0,
		logicTestTask("p"), coreTestTask(""), logicTestTask("c", "p")))
	tr := coreTestFinish(t, e, "S.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.2" {
		t.Fatalf("commands %v, want only the order successor S.2", tr.Commands)
	}
	tr = coreTestFinish(t, e, "S.2", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.3" {
		t.Fatalf("commands %v, want the need consumer S.3", tr.Commands)
	}
	coreTestFinish(t, e, "S.3", StateCompleted)
	e = coreTestEngine(t, 4)
	coreTestSubmit(t, e, "N", coreTestBatch(ModeSequential, 0,
		logicTestTask("p"), coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask("")), logicTestTask("c", "p")))
	coreTestFinish(t, e, "N.1", StateCompleted)
	coreTestFinish(t, e, "N.2.1", StateCompleted)
	tr = coreTestFinish(t, e, "N.2.2", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "N.3" {
		t.Fatalf("commands %v, want the need consumer N.3", tr.Commands)
	}
	e = coreTestEngine(t, 4)
	coreTestSubmit(t, e, "K", coreTestBatch(ModeSequential, 0,
		logicTestTask("p"), coreTestTask(""), logicTestTaskIf("f", logicTestStrptr("false")), logicTestTask("d", "p")))
	tr = coreTestFinish(t, e, "K.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "K.2" {
		t.Fatalf("commands %v, want only K.2", tr.Commands)
	}
	tr = coreTestFinish(t, e, "K.2", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "K.4" {
		t.Fatalf("commands %v, want K.4 started through f's skip", tr.Commands)
	}
}

// P1e OnFailContinue contracts on one sequential fixture. A failing logic
// leaf must not gate later siblings: the legacy successor of a failed logic
// leaf starts on order (no implicit gate), an explicit-needs consumer skips
// through its own decision while the legacy child after it still starts, a
// statically false leaf is a neutral skip that hands the order to its legacy
// successor, and a decided-true always() leaf runs after the earlier failure.
// Hand-traced against settle→decide→admit: each settle appends the terminal
// fact, decide evaluates only newly evaluable leaves once, and admit admits
// the single sequential head leaf per pass.
func TestCoreSequentialOnFailContinueDoesNotGateLegacySiblings(t *testing.T) {
	e := coreTestEngine(t, 4)
	spec := coreTestBatch(ModeSequential, 0,
		logicTestTask("p"),
		logicTestTask("c", "p"),
		coreTestTask(""),
		logicTestTaskIf("f", logicTestStrptr("false")),
		coreTestTask(""),
		logicTestTaskIf("z", logicTestStrptr("always()")))
	spec.Batch.OnFail = OnFailContinue
	tr := coreTestSubmit(t, e, "S", spec)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.1" {
		t.Fatalf("submit commands %v, want only S.1", tr.Commands)
	}

	// (1) p fails; the implicit gate must not fire on the legacy successor.
	tr = coreTestFinish(t, e, "S.1", StateFailed)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.3" || tr.Commands[0].Token <= 0 {
		t.Fatalf("commands %v, want only legacy S.3 started after the failed logic leaf", tr.Commands)
	}
	if v, _ := e.View("S.1"); v.State != StateFailed || v.Attempts != 1 || v.Cause != CauseNone {
		t.Fatal(v)
	}

	// (2) the explicit-needs consumer skips on its own decision while the
	// legacy child after it still starts in the same transition.
	tr = coreTestFinish(t, e, "S.3", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.5" {
		t.Fatalf("commands %v, want only legacy S.5 after the needs skip", tr.Commands)
	}
	if v, _ := e.View("S.2"); v.State != StateSkipped || v.Attempts != 0 || v.Cause != CauseNone ||
		v.Outcome.Code != reasonNeedsNotSuccessful || v.Outcome.State != StateSkipped {
		t.Fatal(v)
	}

	// (3) the statically false leaf is a neutral skip handing the order on.
	tr = coreTestFinish(t, e, "S.5", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.6" {
		t.Fatalf("commands %v, want always() leaf S.6 after the false skip", tr.Commands)
	}
	if v, _ := e.View("S.4"); v.State != StateSkipped || v.Attempts != 0 || v.Cause != CauseNone ||
		v.Outcome.Code != reasonConditionFalse || v.Outcome.State != StateSkipped {
		t.Fatal(v)
	}

	// (4) the decided-true always() leaf runs despite the earlier failure.
	if v, _ := e.View("S.6"); v.State != StateStarting || v.Attempts != 1 {
		t.Fatal(v)
	}
	tr = coreTestFinish(t, e, "S.6", StateCompleted)
	root, _ := e.View("S")
	if !root.State.Terminal() || root.State != StateFailed {
		t.Fatal(root)
	}
	if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].Root != "S" || tr.SettledRoots[0].State != StateFailed {
		t.Fatal(tr.SettledRoots)
	}
}

// Regression: removing SequentialStopOnFail lets a second broken fromJSON if evaluate in the same drain pass after the first one fails.
func TestCoreSequentialDecisionErrorStopsSamePassSuccessors(t *testing.T) {
	inputs, err := logic.ParseInputs([]byte(`{"broken":"{"}`))
	if err != nil {
		t.Fatal(err)
	}
	spec := coreTestBatch(ModeSequential, 0,
		logicTestTaskIf("bad1", logicTestStrptr("fromJSON(inputs.broken) == true")),
		logicTestTaskIf("bad2", logicTestStrptr("fromJSON(inputs.broken) == true")),
		logicTestTaskIf("f", logicTestStrptr("false")),
		coreTestBatch(ModeSequential, 0, logicTestTaskIf("nested", logicTestStrptr("false")), coreTestTask("")))
	spec.Batch.OnFail, spec.Batch.Inputs = OnFailStop, inputs
	e := coreTestEngine(t, 4)
	evaluated := map[ID]int{}
	e.decisions = &decisionInstrument{observe: func(id ID, _ logic.Outcome, _ string) { evaluated[id]++ }}
	tr := coreTestSubmit(t, e, "S", spec)
	if len(tr.Commands) != 0 || len(tr.Logic.Decisions) != 1 || tr.Logic.Decisions[0] != (LogicDecisionRecord{Root: "S", Node: "S.1", State: StateFailed, Reason: codeConditionError}) {
		t.Fatalf("stop transition commands=%+v decisions=%+v", tr.Commands, tr.Logic.Decisions)
	}
	if evaluated["S.1"] != 1 || evaluated["S.2"] != 0 || evaluated["S.3"] != 0 || evaluated["S.4.1"] != 0 {
		t.Fatalf("stop evaluations %+v", evaluated)
	}
	for _, id := range []ID{"S.2", "S.3", "S.4", "S.4.1", "S.4.2"} {
		v, ok := e.View(id)
		if !ok || v.State != StateSkipped || v.Cause != CauseStopOnFail || v.Attempts != 0 || v.Token != 0 || v.Outcome.Code != "" {
			t.Fatalf("stop successor %s: %+v", id, v)
		}
	}
	if v, _ := e.View("S.1"); v.State != StateFailed || v.Outcome.Code != codeConditionError || v.Attempts != 0 || v.Token != 0 {
		t.Fatalf("unstarted decision error %+v", v)
	}

	// Continue mode evaluates both broken predicates and records each error.
	continued := spec
	continued.Batch = &BatchSpec{Mode: ModeSequential, OnFail: OnFailContinue, Items: spec.Batch.Items[:2], Inputs: spec.Batch.Inputs}
	cont := coreTestEngine(t, 4)
	contTr := coreTestSubmit(t, cont, "C", continued)
	if len(contTr.Logic.Decisions) != 2 {
		t.Fatalf("continue decisions %+v", contTr.Logic.Decisions)
	}
	for i, id := range []ID{"C.1", "C.2"} {
		v, _ := cont.View(id)
		if contTr.Logic.Decisions[i] != (LogicDecisionRecord{Root: "C", Node: id, State: StateFailed, Reason: codeConditionError}) || v.State != StateFailed || v.Outcome.Code != codeConditionError || v.Attempts != 0 {
			t.Fatalf("continue decision %s: view=%+v record=%+v", id, v, contTr.Logic.Decisions[i])
		}
	}
}

// Host-close before a needs consumer is ready: the running first-position
// producer is stopped, the pending consumer goes terminal host-caused with
// no decision evaluation and no dispatch, and a later producer report never
// revives it or dispatches anything.
func TestCoreHostCloseBeforeReadyConsumerStaysTerminalHostCaused(t *testing.T) {
	e := coreTestEngine(t, 2)
	sub := coreTestSubmit(t, e, "H", coreTestBatch(ModeSequential, 0,
		logicTestTask("p"), logicTestTask("c", "p")))
	if len(sub.Commands) != 1 || sub.Commands[0].Node != "H.1" || sub.Commands[0].Token <= 0 {
		t.Fatalf("submit commands %v, want the first-position producer H.1", sub.Commands)
	}
	token := sub.Commands[0].Token
	coreTestApply(t, e, Event{Type: EventStarted, Node: "H.1", Token: token})
	var obs int
	e.decisions = &decisionInstrument{observe: func(ID, logic.Outcome, string) { obs++ }}

	tr := coreTestApply(t, e, Event{Type: EventHostClosing})
	if obs != 0 {
		t.Fatal("decision observed during host close", obs)
	}
	if len(tr.Commands) != 1 || tr.Commands[0].Type != CommandStopLeaf || tr.Commands[0].Node != "H.1" {
		t.Fatalf("close commands %v, want only the producer stop", tr.Commands)
	}
	if v, _ := e.View("H.1"); v.State != StateCancelling || v.Cause != CauseHostClosing {
		t.Fatal(v)
	}
	if v, _ := e.View("H.2"); v.State != StateInterrupted || v.Cause != CauseHostClosing ||
		v.Attempts != 0 || v.Outcome.Code != "" {
		t.Fatal(v)
	}

	tr = coreTestApply(t, e, Event{Type: EventSettled, Node: "H.1", Token: token, Result: Result{State: StateCompleted}})
	if obs != 0 || len(tr.Commands) != 0 {
		t.Fatal("late producer report revived work", obs, tr.Commands)
	}
	if v, _ := e.View("H.2"); v.State != StateInterrupted || v.Cause != CauseHostClosing || v.Attempts != 0 {
		t.Fatal(v)
	}
	if root, _ := e.View("H"); !root.State.Terminal() || root.State != StateInterrupted || root.Cause != CauseHostClosing {
		t.Fatal(root)
	}
}

// First logic-bearing Add into a previously logic-free sequential parent: the
// initial sibling-graph bind must union the parent's EXISTING direct children
// with the staged append (P1e Add contract), not bind the append alone. The
// legacy child joins as an anonymous sequential order item at graph index 0
// with the appended logic leaf at index 1, so the append cannot start until
// the preexisting child is terminal. Hand-traced against real Add validation
// (refreshAddLogic): the legacy parent has no logicSubtree, the staged logic
// child forces direct=true, so refreshLogic takes the first-bind path with
// extra = staged children — where the union below must happen.
func TestCoreFirstLogicAddIntoLegacySequentialParentBindsExistingChildren(t *testing.T) {
	e := coreTestEngine(t, 4)
	tr := coreTestSubmit(t, e, "S", coreTestBatch(ModeSequential, 0, coreTestTask("g")))
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.1" || tr.Commands[0].Token <= 0 {
		t.Fatalf("submit commands %v, want only legacy S.1", tr.Commands)
	}

	// First assertion: the graph item/edge union. Two items — the anonymous
	// legacy order item and the appended logic leaf — plus the order edge
	// item[0] -> item[1] through the sequential flag.
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "S", Items: []Spec{logicTestTask("b")}})
	parent := e.nodes["S"]
	if parent == nil || parent.logicGraph == nil || len(parent.logicGraph.Items) != 2 {
		t.Fatalf("graph items %v, want legacy child and appended leaf union", parent)
	}
	if parent.logicGraph.Items[0].Name != "" || !parent.logicGraph.Items[0].Sequential ||
		parent.logicGraph.Items[1].Name != "b" || !parent.logicGraph.Items[1].Sequential {
		t.Fatalf("items %+v, want [legacy order item, b] both sequential", parent.logicGraph.Items)
	}
	if len(parent.logicGraph.Edges) != 1 || parent.logicGraph.Edges[0] != (logic.Edge{From: 0, To: 1, Kind: "order"}) {
		t.Fatalf("edges %v, want exactly [{0 1 order}]", parent.logicGraph.Edges)
	}
	if len(parent.logicMembers) != 1 || parent.logicMembers[0] != e.nodes["S.2"] ||
		len(parent.logicItemAt) != 2 || parent.logicItemAt[0] != -1 || parent.logicItemAt[1] != 0 {
		t.Fatalf("member/item mapping members=%v itemAt=%v", parent.logicMembers, parent.logicItemAt)
	}

	// The appended leaf must not start while the preexisting child runs.
	if v, _ := e.View("S.2"); v.State != StatePending || v.Attempts != 0 {
		t.Fatal(v)
	}

	// Only the old child's terminality admits the appended leaf.
	tr = coreTestFinish(t, e, "S.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.2" || tr.Commands[0].Token <= 0 {
		t.Fatalf("commands %v, want appended leaf S.2 after legacy S.1 terminal", tr.Commands)
	}
	if v, _ := e.View("S.2"); v.State != StateStarting || v.Attempts != 1 {
		t.Fatal(v)
	}
}

// Logic-free Add into a sequential parent that ALREADY carries a frozen
// sibling graph (direct logic leaf bound at submit): refreshAddLogic calls
// refreshLogic with direct=false (no staged logic), and the old early return
// skipped the rebind, so the appended order-only sibling never joined the
// union. Hand-traced through real Apply(Add): parent S has logicSubtree=true
// and logicGraph != nil from the submit bind; the staged legacy child sets
// nothing, so direct=false — the sequential/graph/extra branch must rebind
// n.children + extra so the Add union contract holds for plain children too.
func TestCoreLogicFreeAddIntoExistingSequentialGraphAppendsOrderSibling(t *testing.T) {
	e := coreTestEngine(t, 4)
	sub := coreTestSubmit(t, e, "S", coreTestBatch(ModeSequential, 0,
		logicTestTask("a"), coreTestTask("g")))
	if len(sub.Commands) != 1 || sub.Commands[0].Node != "S.1" || sub.Commands[0].Token <= 0 {
		t.Fatalf("submit commands %v, want only the direct logic leaf S.1", sub.Commands)
	}
	parent := e.nodes["S"]
	if parent == nil || parent.logicGraph == nil || len(parent.logicGraph.Items) != 2 {
		t.Fatalf("pre-Add graph %v, want [a, legacy g] bound at submit", parent)
	}

	// First assertion: the post-Add union. The legacy/plain append joins as a
	// third sequential order item; the exact order edge set is the full chain
	// a -> g -> new sibling (item indices 0,1,2).
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "S", Items: []Spec{coreTestTask("h")}})
	if len(parent.logicGraph.Items) != 3 {
		t.Fatalf("post-Add items %+v, want [a, g, h] union", parent.logicGraph.Items)
	}
	if parent.logicGraph.Items[0].Name != "a" || parent.logicGraph.Items[1].Name != "" ||
		parent.logicGraph.Items[2].Name != "" {
		t.Fatalf("items %+v, want [named a, two anonymous order items]", parent.logicGraph.Items)
	}
	wantEdges := []logic.Edge{{From: 0, To: 1, Kind: "order"}, {From: 1, To: 2, Kind: "order"}}
	if len(parent.logicGraph.Edges) != 2 || parent.logicGraph.Edges[0] != wantEdges[0] ||
		parent.logicGraph.Edges[1] != wantEdges[1] {
		t.Fatalf("edges %v, want exactly %v", parent.logicGraph.Edges, wantEdges)
	}
	if len(parent.logicMembers) != 1 || parent.logicMembers[0] != e.nodes["S.1"] ||
		len(parent.logicItemAt) != 3 || parent.logicItemAt[0] != 0 ||
		parent.logicItemAt[1] != -1 || parent.logicItemAt[2] != -1 {
		t.Fatalf("member/item mapping members=%v itemAt=%v", parent.logicMembers, parent.logicItemAt)
	}

	// The new order edge g -> h is enforced: h stays pending behind g.
	tr := coreTestFinish(t, e, "S.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.2" {
		t.Fatalf("commands %v, want S.2 after S.1", tr.Commands)
	}
	tr = coreTestFinish(t, e, "S.2", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "S.3" || tr.Commands[0].Token <= 0 {
		t.Fatalf("commands %v, want appended plain child S.3 gated by order edge g->h", tr.Commands)
	}
	if v, _ := e.View("S.3"); v.State != StateStarting || v.Attempts != 1 {
		t.Fatal(v)
	}
}

// Sequential stop wins over a decision-error predecessor: a decision error is
// a failed direct child, so the later always() sibling is skipped by the
// structural stop in the same transition and never starts. Budget 2 makes the
// if-true consumer exhaust on its bool node (see TestCoreDecideWorkBudgetLimits).
func TestCoreSequentialStopOnFailWinsOverDecisionErrorSuccessor(t *testing.T) {
	e := coreTestEngine(t, 4)
	coreTestSubmit(t, e, "S", coreTestBatch(ModeSequential, 0,
		logicTestTask("a"),
		logicTestTaskIf("c", logicTestStrptr("true"), "a"),
		logicTestTaskIf("d", logicTestStrptr("always()"))))
	e.decisions = &decisionInstrument{budget: 2}
	tr := coreTestFinish(t, e, "S.1", StateCompleted)
	if len(tr.Commands) != 0 {
		t.Fatalf("commands %v, want none: the decision failure of S.2 stops S.3", tr.Commands)
	}
	if v, _ := e.View("S.2"); v.State != StateFailed || v.Attempts != 0 || v.Outcome.Code != codeConditionError {
		t.Fatal(v)
	}
	if v, _ := e.View("S.3"); v.State != StateSkipped || v.Cause != CauseStopOnFail || v.Attempts != 0 {
		t.Fatalf("always() sibling after a decision failure: %+v", v)
	}
	if root, _ := e.View("S"); root.State != StateFailed {
		t.Fatal(root)
	}
}

// TestEngineParkAdmissionBarrier pins the capacity fence between the park
// lane and physical liveness (joint plan #263 row E, resume design §3
// capacity choice): only Y releases the unit, a parallel competitor cannot
// start before Y, C wins the ordinary gates before any Start, the
// sequential order gate is never released by a parked head, work is fair
// across roots, and the public Runner path has no park intake.
func TestEngineParkAdmissionBarrier(t *testing.T) {
	t.Run("competitor-starts-only-after-y", func(t *testing.T) {
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		// P and A release nothing: the queued competitor stays pending.
		tr := parkTestApply(t, e, Event{Type: EventSubmit, Root: "b", Spec: Spec{Batch: &BatchSpec{Mode: ModeParallel, Items: []Spec{{Task: &TaskSpec{Kind: "controlled"}}}}}})
		if len(tr.Commands) != 0 || e.active != 1 {
			t.Fatalf("started before Y: active=%d cmds=%+v", e.active, tr.Commands)
		}
		// Y returns the unit and the SAME transition admits the queued root.
		tr = parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		if len(tr.Commands) != 1 || tr.Commands[0].Node != "b.1" {
			t.Fatalf("competitor admission after Y: cmds=%+v", tr.Commands)
		}
		if e.active != 1 {
			t.Fatalf("rebalance accounting: %d", e.active)
		}
	})
	t.Run("group-cap-freed-at-y-and-respected-at-c", func(t *testing.T) {
		e := parkTestEngine(t, 4, map[string]int{"g": 1})
		token := parkTestLeaf(t, e, "a", "g")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
		// The parked leaf returned its group slot; another g leaf starts.
		bToken := parkTestLeaf(t, e, "b", "g")
		// C never takes the group slot back by itself (f1): the resume is
		// deferred, A stays, no attempt increment, no dispatch.
		tr := parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1))
		if len(tr.Commands) != 0 || e.active != 1 || e.nodes["a.1"].park.Phase != park.PhaseAnswered || !e.nodes["a.1"].parkResume {
			t.Fatalf("deferred resume: cmds=%d active=%d", len(tr.Commands), e.active)
		}
		// The same ordered scheduler admits the continuation with the slot
		// freed by b's settle: R, charged, dispatch after the settle commit.
		tr = parkTestApply(t, e, Event{Type: EventSettled, Node: "b.1", Token: bToken, Result: Result{State: StateCompleted}})
		if len(tr.Commands) != 1 || tr.Commands[0].Node != "a.1" || e.active != 1 ||
			e.nodes["a.1"].park.Phase != park.PhaseResumed || !e.nodes["a.1"].park.Charged {
			t.Fatalf("resume dispatch/accounting: cmds=%+v active=%d", tr.Commands, e.active)
		}
	})
	t.Run("sequential-order-gate-holds-through-park", func(t *testing.T) {
		e := parkTestEngine(t, 2, nil)
		spec := Spec{Batch: &BatchSpec{Mode: ModeSequential, OnFail: OnFailContinue, Items: []Spec{
			{Task: &TaskSpec{Kind: "controlled"}}, {Task: &TaskSpec{Kind: "controlled"}},
		}}}
		coreTestApply(t, e, Event{Type: EventSubmit, Root: "s", Spec: spec})
		v, _ := e.View("s.1")
		coreTestApply(t, e, Event{Type: EventStarted, Node: "s.1", Token: v.Token})
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "s.1", v.Token, 1))
		// Free global capacity, but a parked (non-terminal) head blocks the
		// sequential successor; Y alone does not release the order gate.
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "s.1", v.Token, 1))
		if s2, _ := e.View("s.2"); s2.State != StatePending {
			t.Fatalf("successor started behind parked head: %s", s2.State)
		}
		// Expiry of the returned unit settles the head; the successor is
		// admitted in that same transition.
		parkTestApply(t, e, parkTestEvent(EventQuestionExpired, "s.1", v.Token, 1))
		if s2, _ := e.View("s.2"); s2.State != StateStarting {
			t.Fatalf("successor not admitted after head terminal: %s", s2.State)
		}
	})
	t.Run("expired-head-cancels-successors", func(t *testing.T) {
		// OnFail=stop sequential: the expired head is a failure-family
		// terminal, so later siblings are cancelled, never started (the
		// RC-E-Reduce revert oracle "skip cancelled successors").
		e := parkTestEngine(t, 2, nil)
		spec := Spec{Batch: &BatchSpec{Mode: ModeSequential, OnFail: OnFailStop, Items: []Spec{
			{Task: &TaskSpec{Kind: "controlled"}}, {Task: &TaskSpec{Kind: "controlled"}},
		}}}
		coreTestApply(t, e, Event{Type: EventSubmit, Root: "q", Spec: spec})
		v, _ := e.View("q.1")
		coreTestApply(t, e, Event{Type: EventStarted, Node: "q.1", Token: v.Token})
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "q.1", v.Token, 1))
		parkTestApply(t, e, parkTestEvent(EventQuestionExpired, "q.1", v.Token, 1)) // containment hold
		tr := parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "q.1", v.Token, 1))
		if q2, _ := e.View("q.2"); q2.State != StateSkipped || q2.Cause != CauseStopOnFail {
			t.Fatalf("successor not skipped: %+v", q2)
		}
		if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].State != StateFailed ||
			tr.SettledRoots[0].Counts.TimedOut != 1 || tr.SettledRoots[0].Counts.Skipped != 1 {
			t.Fatalf("root summary %+v", tr.SettledRoots)
		}
	})
}

// TestEngineParkCorrectionSemantics pins the corrected park engine
// semantics: whole-event strict validation, first-cause latch + containment
// on expiry while charged, K disposition on stop and on ordinary settle,
// ancestor MaxParallel gating of C, and the charge ledgers at C.
func TestEngineParkCorrectionSemantics(t *testing.T) {
	t.Run("strict-event-fields", func(t *testing.T) {
		e := parkTestEngine(t, 2, nil)
		token := parkTestLeaf(t, e, "a", "")
		// Whole-event validation (L10): any field the park contract does
		// not carry pollutes the event and rejects it whole, engine
		// untouched, before any semantic check.
		for _, pollute := range []func(*Event){
			func(ev *Event) { ev.Root = "a" },
			func(ev *Event) { ev.Group = "g" },
			func(ev *Event) { ev.Op = ControlOpStop },
			func(ev *Event) { ev.Reason = RejectCapacity },
			func(ev *Event) { ev.Code = "boom" },
			func(ev *Event) { ev.Result = Result{State: StateCompleted} },
			func(ev *Event) { ev.Items = []Spec{{Task: &TaskSpec{Kind: "controlled"}}} },
		} {
			ev := parkTestEvent(EventParkPublished, "a.1", token, 1)
			pollute(&ev)
			parkTestReject(t, e, ev)
		}
		// The engine is untouched: a clean publish still allocates Seq 1.
		tr := parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		if len(tr.Park) != 1 || tr.Park[0].Seq != 1 || tr.Park[0].Phase != park.PhaseWaiting ||
			tr.Park[0].Node != "a.1" || tr.Park[0].Token != token {
			t.Fatalf("park delta %+v", tr.Park)
		}
		if a := e.nodes["a.1"].park; a == nil || a.Seq != 1 || a.Phase != park.PhaseWaiting || !a.Charged {
			t.Fatalf("attempt %+v", a)
		}
	})
	t.Run("expire-while-charged-latches-cause-and-contains", func(t *testing.T) {
		e := parkTestEngine(t, 2, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		tr := parkTestApply(t, e, parkTestEvent(EventQuestionExpired, "a.1", token, 1))
		// The cause is latched NOW and the unconfirmed activity is contained.
		if v, _ := e.View("a.1"); v.Cause != CauseTimeout || v.State != StateCancelling || !v.ControlPending {
			t.Fatalf("expiry latch %+v", v)
		}
		if len(tr.Commands) != 1 || tr.Commands[0].Type != CommandStopLeaf || tr.Commands[0].Node != "a.1" {
			t.Fatalf("containment commands %+v", tr.Commands)
		}
		// A later stop cannot beat the earlier expiry (first cause wins) and
		// must not duplicate the containment command.
		tr = parkTestApply(t, e, Event{Type: EventStopRequested, Node: "a.1"})
		if len(tr.Commands) != 0 {
			t.Fatalf("duplicate containment %+v", tr.Commands)
		}
		if v, _ := e.View("a.1"); v.Cause != CauseTimeout {
			t.Fatalf("first cause overwritten: %+v", v)
		}
		// The containment Y returns the unit exactly once and settles
		// timed_out, never cancelled.
		tr = parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		if v, _ := e.View("a.1"); v.State != StateTimedOut || v.Cause != CauseTimeout {
			t.Fatalf("settlement %+v", v)
		}
		if e.active != 0 {
			t.Fatalf("unit ledger after containment: %d", e.active)
		}
		if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].State != StateFailed || tr.SettledRoots[0].Counts.TimedOut != 1 {
			t.Fatalf("root summary %+v", tr.SettledRoots)
		}
	})
	t.Run("stop-while-waiting-cancels-question", func(t *testing.T) {
		e := parkTestEngine(t, 2, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		tr := parkTestApply(t, e, Event{Type: EventStopRequested, Node: "a.1"})
		// K disposition recorded, charge retained (L9) until containment Y.
		if len(tr.Park) != 1 || tr.Park[0].Phase != park.PhaseCancelled {
			t.Fatalf("cancel delta %+v", tr.Park)
		}
		if c := parkTestCounts(e, "a"); c.ParkedCharged != 1 || c.WaitingForAnswer != 0 {
			t.Fatalf("counts after stop %+v", c)
		}
		if v, _ := e.View("a.1"); v.Cause != CauseStop || v.State != StateCancelling {
			t.Fatalf("stop view %+v", v)
		}
		tr = parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
		if v, _ := e.View("a.1"); v.State != StateCancelled || v.Cause != CauseStop {
			t.Fatalf("settlement %+v", v)
		}
		if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].State != StateCancelled || tr.SettledRoots[0].Counts.Cancelled != 1 {
			t.Fatalf("root summary %+v", tr.SettledRoots)
		}
	})
	t.Run("containment-y-of-charged-r-under-cause-settles-directly", func(t *testing.T) {
		// Stop latches CauseStop on the charged R (Cancelling + stop
		// command); the containment Y then releases the unit and the
		// uncharged, quiesced leaf settles DIRECTLY to the cause state in
		// the SAME transition — no extra stop command, no Cancelling wait
		// (L9/B5). The hard-deadline variant preserves task_deadline.
		build := func(t *testing.T) (*Engine, ID, uint64, uint64) {
			e := parkTestEngine(t, 2, nil)
			token := parkTestLeaf(t, e, "a", "")
			parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
			parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "a.1", token, 1))
			parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "a.1", token, 1))
			tr := parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "a.1", token, 1))
			// The admit loop armed the continuation under a NEW token.
			if len(tr.Commands) != 1 || tr.Commands[0].Token == token {
				t.Fatalf("continuation dispatch %+v", tr.Commands)
			}
			if a := e.nodes["a.1"].park; a.Phase != park.PhaseResumed || !a.Charged {
				t.Fatalf("precondition: attempt %+v", a)
			}
			return e, "a.1", tr.Commands[0].Token, token
		}
		e, node, token, _ := build(t)
		tr := parkTestApply(t, e, Event{Type: EventStopRequested, Node: node})
		if v, _ := e.View(node); v.Cause != CauseStop || v.State != StateCancelling {
			t.Fatalf("stop latch %+v", v)
		}
		tr = parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, node, token, 1))
		if v, _ := e.View(node); v.State != StateCancelled || v.Cause != CauseStop || v.ControlPending {
			t.Fatalf("direct settlement %+v", v)
		}
		if len(tr.Commands) != 0 {
			t.Fatalf("extra stop command after Y: %+v", tr.Commands)
		}
		if e.active != 0 {
			t.Fatalf("unit ledger after Y: %d", e.active)
		}
		e, node, token, _ = build(t)
		parkTestApply(t, e, Event{Type: EventDeadlineExpired, Node: node, Token: token})
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, node, token, 1))
		if v, _ := e.View(node); v.State != StateTimedOut || v.Outcome.Code != "task_deadline" {
			t.Fatalf("hard deadline outcome %+v", v)
		}
	})
	t.Run("ordinary-settle-disposes-unresolved-question", func(t *testing.T) {
		// A settled leaf must not leave a stale W phase or a stale charge.
		e := parkTestEngine(t, 2, nil)
		token := parkTestLeaf(t, e, "a", "")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "a.1", token, 1))
		tr := parkTestApply(t, e, Event{Type: EventSettled, Node: "a.1", Token: token, Result: Result{State: StateCompleted}})
		if v, _ := e.View("a.1"); v.State != StateCompleted {
			t.Fatalf("settle view %+v", v)
		}
		if c := parkTestCounts(e, "a"); c.Completed != 1 || c.WaitingForAnswer != 0 || c.ParkedCharged != 0 {
			t.Fatalf("counts after settle %+v", c)
		}
		if len(tr.Park) != 1 || tr.Park[0].Phase != park.PhaseCancelled {
			t.Fatalf("settle delta %+v", tr.Park)
		}
		if e.active != 0 {
			t.Fatalf("unit ledger after settle: %d", e.active)
		}
	})
	t.Run("ancestor-parallel-cap-gates-resume", func(t *testing.T) {
		e := parkTestEngine(t, 4, nil)
		spec := Spec{Batch: &BatchSpec{Mode: ModeParallel, MaxParallel: 1, Items: []Spec{
			{Task: &TaskSpec{Kind: "controlled"}}, {Task: &TaskSpec{Kind: "controlled"}},
		}}}
		coreTestApply(t, e, Event{Type: EventSubmit, Root: "r", Spec: spec})
		v1, _ := e.View("r.1")
		coreTestApply(t, e, Event{Type: EventStarted, Node: "r.1", Token: v1.Token})
		parkTestApply(t, e, parkTestEvent(EventParkPublished, "r.1", v1.Token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, "r.1", v1.Token, 1))
		parkTestApply(t, e, parkTestEvent(EventAnswerAccepted, "r.1", v1.Token, 1))
		// Y freed the unit, so the sibling admits and holds the ancestor
		// parallel charge.
		v2, _ := e.View("r.2")
		if v2.State != StateStarting {
			t.Fatalf("sibling not admitted after Y: %s", v2.State)
		}
		parkTestApply(t, e, Event{Type: EventStarted, Node: "r.2", Token: v2.Token})
		// The ancestor MaxParallel charge defers C exactly like a fresh
		// start: accepted, but nothing charged or dispatched.
		tr := parkTestApply(t, e, parkTestEvent(EventAnswerConsumed, "r.1", v1.Token, 1))
		if len(tr.Commands) != 0 || len(tr.Park) != 0 || !e.nodes["r.1"].parkResume {
			t.Fatalf("deferred resume moved state: cmds=%+v park=%+v", tr.Commands, tr.Park)
		}
		if a := e.nodes["r.1"].park; a.Phase != park.PhaseAnswered || a.Charged {
			t.Fatalf("deferred resume mutated the attempt: %+v", a)
		}
		// The settle that freed the ancestor slot admits the deferred
		// continuation in the SAME ordered transition: R, charged, and the
		// Start dispatch published only after that commit.
		parkTestApply(t, e, Event{Type: EventSettled, Node: "r.2", Token: v2.Token, Result: Result{State: StateCompleted}})
		if e.active != 1 || e.nodes["r.1"].park.Phase != park.PhaseResumed || !e.nodes["r.1"].park.Charged {
			t.Fatalf("resume accounting active=%d park=%+v", e.active, e.nodes["r.1"].park)
		}
		if c := parkTestCounts(e, "r"); c.ParkedCharged != 1 || c.Active != 1 {
			t.Fatalf("resumed counts %+v", c)
		}
	})
}

// TestEngineParkOutcomeCodesAndRejectedClaim pins the L8 outcome codes through
// the containment Y and the transient rejection of a continuation claim.
func TestEngineParkOutcomeCodesAndRejectedClaim(t *testing.T) {
	waiting := func(t *testing.T, root ID) (*Engine, ID, uint64) {
		e := parkTestEngine(t, 1, nil)
		token := parkTestLeaf(t, e, root, "")
		node := ID(string(root) + ".1")
		parkTestApply(t, e, parkTestEvent(EventParkPublished, node, token, 1))
		return e, node, token
	}
	t.Run("hard-deadline-keeps-task-deadline-through-containment-y", func(t *testing.T) {
		e, node, token := waiting(t, "w")
		parkTestApply(t, e, Event{Type: EventDeadlineExpired, Node: node, Token: token})
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, node, token, 1))
		if v, _ := e.View(node); v.State != StateTimedOut || v.Outcome.Code != "task_deadline" {
			t.Fatalf("hard deadline outcome %+v", v)
		}
	})
	t.Run("question-ttl-carries-question-expired", func(t *testing.T) {
		e, node, token := waiting(t, "q")
		parkTestApply(t, e, parkTestEvent(EventQuestionExpired, node, token, 1))
		parkTestApply(t, e, parkTestEvent(EventParkAcknowledged, node, token, 1))
		if v, _ := e.View(node); v.State != StateTimedOut || v.Outcome.Code != "question_expired" {
			t.Fatalf("question TTL outcome %+v", v)
		}
	})
	rejected := func(t *testing.T) (*Engine, NodeView) {
		e, node, token := waiting(t, "a")
		for _, typ := range []EventType{EventParkAcknowledged, EventAnswerAccepted, EventAnswerConsumed} {
			parkTestApply(t, e, parkTestEvent(typ, node, token, 1))
		}
		v, _ := e.View(node)
		if v.Attempts != 2 || v.Token == token {
			t.Fatalf("continuation admission %+v", v)
		}
		parkTestApply(t, e, Event{Type: EventStartRejected, Node: node, Token: v.Token, Reason: RejectCapacity})
		return e, v
	}
	t.Run("rejected-claim-restores-a-without-an-attempt", func(t *testing.T) {
		e, claim := rejected(t)
		v, _ := e.View("a.1")
		a := e.nodes["a.1"].park
		if v.State != StatePending || v.Attempts != 1 || e.active != 0 ||
			a.Phase != park.PhaseAnswered || a.Charged || !a.Quiesced || !e.nodes["a.1"].parkResume {
			t.Fatalf("claim %+v restored to view=%+v park=%+v active=%d", claim, v, a, e.active)
		}
	})
	t.Run("pending-a-hard-deadline-settles-k-task-deadline", func(t *testing.T) {
		e, _ := rejected(t)
		v, _ := e.View("a.1")
		tr := parkTestApply(t, e, Event{Type: EventDeadlineExpired, Node: "a.1", Token: v.Token})
		got, _ := e.View("a.1")
		if got.State != StateTimedOut || got.Outcome.Code != "task_deadline" || e.nodes["a.1"].park.Phase != park.PhaseCancelled ||
			len(tr.Park) != 1 || tr.Park[0].Phase != park.PhaseCancelled {
			t.Fatalf("pending A deadline: view=%+v park=%+v delta=%+v", got, e.nodes["a.1"].park, tr.Park)
		}
	})
	t.Run("pending-a-stop-settles-k", func(t *testing.T) {
		e, _ := rejected(t)
		tr := parkTestApply(t, e, Event{Type: EventStopRequested, Node: "a.1"})
		got, _ := e.View("a.1")
		if got.State != StateCancelled || e.nodes["a.1"].park.Phase != park.PhaseCancelled || len(tr.Park) != 1 {
			t.Fatalf("pending A stop: view=%+v park=%+v delta=%+v", got, e.nodes["a.1"].park, tr.Park)
		}
	})
}

func TestCoreStartRejectedEffectUnknownMapsToInterrupted(t *testing.T) {
	e := coreTestEngine(t, 2)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("g")))
	n, _ := e.View("R.1")
	coreTestApply(t, e, Event{
		Type: EventStartRejected, Node: n.ID, Token: n.Token,
		Reason: RejectFailure, Code: CodeEffectUnknown,
	})
	got, _ := e.View("R.1")
	if got.State != StateInterrupted || got.Cause != CauseNone || got.Outcome.Code != CodeEffectUnknown {
		t.Fatalf("effect unknown start must settle interrupted with allowed cause and code: %+v", got)
	}
}
