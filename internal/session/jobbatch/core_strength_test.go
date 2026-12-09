package jobbatch

import (
	"testing"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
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
