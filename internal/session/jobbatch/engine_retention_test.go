package jobbatch

import (
	"fmt"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
	"github.com/stretchr/testify/require"
)

// Breaking change: returning boolean(equal) after equalBoxes reports a budget error makes !contains admit this dependent.
func TestEngineContainsBudgetFailureDoesNotStartDependent(t *testing.T) {
	target := strings.Repeat("a", 2048)
	listed := "[" + strings.TrimSuffix(strings.Repeat(`"x",`, 40), ",") + "," + fmt.Sprintf("%q", target) + "]"
	inputs, err := logic.ParseInputs([]byte(fmt.Sprintf(`{"listed":%q,"target":%q}`, listed, target)))
	if err != nil {
		t.Fatal(err)
	}
	consumerSpec := func(inputs string) Spec {
		predicate := "!contains(fromJSON(inputs.listed), inputs.target)"
		graph, err := logic.BindWith([]logic.Item{
			{Name: "p"},
			{Name: "c", Needs: []string{"p"}, If: &predicate},
		}, 0, inputs, "")
		if err != nil {
			t.Fatal(err)
		}
		task := &TaskSpec{Kind: "controlled", logic: &logicDefinition{Name: "c", Needs: []string{"p"}, Program: graph.Programs[1]}}
		return Spec{Task: task}
	}
	producer := logicTestTask("p")
	for _, tc := range []struct {
		name   string
		inputs string
		state  State
	}{
		{"comparison_budget_error", inputs, StateFailed},
		{"short_match_is_skipped", `{"listed":"[\"x\"]","target":"x"}`, StateSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := coreTestEngine(t, 2)
			consumer := consumerSpec(tc.inputs)
			spec := coreTestBatch(ModeParallel, 0, producer, consumer)
			spec.Batch.Inputs = tc.inputs
			start := coreTestSubmit(t, e, "R", spec)
			if len(start.Commands) != 1 || start.Commands[0].Node != "R.1" {
				t.Fatalf("submit starts %+v, want only producer", start.Commands)
			}
			settled := coreTestFinish(t, e, "R.1", StateCompleted)
			if len(settled.Commands) != 0 {
				t.Fatalf("dependent dispatched on %s: %+v", tc.name, settled.Commands)
			}
			view, ok := e.View("R.2")
			if !ok || view.State != tc.state || view.Attempts != 0 || view.Token != 0 {
				t.Fatalf("dependent got %+v, want %s and no attempt", view, tc.state)
			}
			if tc.name == "comparison_budget_error" && view.Outcome.Code != codeConditionError {
				t.Fatalf("decision failure code %q", view.Outcome.Code)
			}
		})
	}
}

// Breaking change: decoding published outputs into map[string]string accepts null as "", allowing the dependant after import.
func TestImportRejectsNullPublishedOutputButAcceptsEmptyString(t *testing.T) {
	producer, err := LogicLeaf("check", "")
	if err != nil {
		t.Fatal(err)
	}
	producer.Task.Outputs = `{"kind":{"source":"resource_type","type":"string"}}`
	consumer, err := LogicLeaf("plain", "needs.check.outputs.kind == ''", "check")
	if err != nil {
		t.Fatal(err)
	}
	imageWithOutput := func(output string) AdoptedRoot {
		return AdoptedRoot{
			RootID: "imports", Epoch: 1, DispatchID: "d", SeqFloor: 4, TokenFloor: 2,
			ProjectionFloor: 4, ParkSeqFloor: 1, DispatchFloor: 1,
			Nodes: []AdoptedNode{
				{ID: "imports", Spec: Spec{Batch: &BatchSpec{Mode: ModeParallel, Notify: NotifyAll, Items: []Spec{producer, consumer}}}, State: StateRunning},
				{ID: "imports.1", Parent: "imports", Ordinal: 1, Spec: producer, State: StateCompleted, Outcome: Outcome{State: StateCompleted}, Token: 1, Outputs: output},
				{ID: "imports.2", Parent: "imports", Ordinal: 2, Spec: consumer, State: StatePending},
			},
		}
	}
	for _, tc := range []struct {
		name       string
		output     string
		wantImport bool
	}{
		{"null_output_refused", `{"kind":null}`, false},
		{"empty_string_imported", `{"kind":""}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, exec, seen, ctx := adoptTestNew(t)
			err := r.importAdopted(ctx, imageWithOutput(tc.output))
			if !tc.wantImport {
				require.Error(t, err)
				require.ErrorIs(t, err, ErrAdoptState)
				require.Empty(t, *seen)
				require.Empty(t, exec.starts)
				runtimeTestClose(t, ctx, r)
				return
			}
			require.NoError(t, err)
			require.NoError(t, r.EnableAdoptedDispatch(ctx, "imports"))
			require.NoError(t, r.CapacityAvailable(ctx, ""))
			attempt := runtimeTestReceive(t, ctx, exec.starts)
			require.Equal(t, ID("imports.2"), attempt.launch.ID)
			var batch *Batch
			r.onLoop(t, ctx, func() { batch = r.batches["imports"] })
			attempt.decision <- runtimeTestDecision{execution: &runtimeTestExecution{}}
			attempt.report(Result{State: StateCompleted})
			runtimeTestWait(t, ctx, batch)
			runtimeTestClose(t, ctx, r)
		})
	}
}

// Walk-set guard: catches removal of the retirement filter at the slice
// level - without it the live scheduling slice keeps every settled root.
func TestCoreSequentialRootsKeepLiveWalkSetEmpty(t *testing.T) {
	e := coreTestEngine(t, 1)
	const n = 64
	for i := 0; i < n; i++ {
		id := ID(fmt.Sprintf("R%d", i))
		coreTestSubmit(t, e, id, coreTestBatch(ModeParallel, 0, coreTestTask("")))
		if len(e.live) != 1 {
			t.Fatalf("live scheduling slice %d after submit %s", len(e.live), id)
		}
		coreTestFinish(t, e, id+".1", StateCompleted)
		if len(e.live) != 0 {
			t.Fatalf("settled root %s left in the live scheduling slice (%d entries)", id, len(e.live))
		}
	}
}

// Separate visit-count guard: with terminal roots retained in the live walk
// set, the settlement, notice and settled-view walks grow linearly with the
// settled-root count - roughly 10*i+1 visits at root i (three forest walks
// of length i per Apply plus the admission scan), about 5*n*n in total,
// ~20k for n=64, while correct retirement costs about 11 per root (~700).
// The 20*n bound therefore fails through growth; the non-zero assertion
// fails first for a broken instrumentation.
func TestCoreWalkVisitsBoundedAcrossRoots(t *testing.T) {
	e := coreTestEngine(t, 1)
	const n = 64
	visits := map[string]int{}
	e.walkInstrument = func(source string, roots int) { visits[source] += roots }
	for i := 0; i < n; i++ {
		id := ID(fmt.Sprintf("R%d", i))
		coreTestSubmit(t, e, id, coreTestBatch(ModeParallel, 0, coreTestTask("")))
		coreTestFinish(t, e, id+".1", StateCompleted)
	}
	total := 0
	for _, count := range visits {
		total += count
	}
	if total == 0 {
		t.Fatal("walk instrumentation counted nothing")
	}
	if total > 20*n {
		t.Fatalf("walk visits %d across %d sequential roots: %v", total, n, visits)
	}
}

// finishAdmitted finishes the leaf named by a Start command returned by a
// previous Apply. The node id and token come from that command, so a wrong
// admission order surfaces as a failed lookup instead of being papered over
// by state-derived tokens.
func finishAdmitted(t *testing.T, e *Engine, cmd Command, state State) Transition {
	t.Helper()
	if cmd.Type != CommandStartLeaf {
		t.Fatalf("not a start command: %+v", cmd)
	}
	if n := e.nodes[cmd.Node]; n == nil || !n.accepted {
		coreTestApply(t, e, Event{Type: EventStarted, Node: cmd.Node, Token: cmd.Token})
	}
	return coreTestApply(t, e, Event{Type: EventSettled, Node: cmd.Node, Token: cmd.Token, Result: Result{State: state}})
}

// Preservation guard, not a regression test: it also passes on the
// unmodified engine and pins the retained-root API against future
// retirement bugs.
func TestCoreRetainedRootAnswersArePreserved(t *testing.T) {
	e := coreTestEngine(t, 2)
	coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestFinish(t, e, "A.1", StateCompleted)
	if v, ok := e.View("A"); !ok || !v.State.Terminal() {
		t.Fatalf("settled root view lost: %v %v", v, ok)
	}
	if v, ok := e.View("A.1"); !ok || !v.State.Terminal() {
		t.Fatalf("settled leaf view lost: %v %v", v, ok)
	}
	s, ok := e.Snapshot("A")
	if !ok || len(s.Descendants) != 1 {
		t.Fatalf("settled root snapshot lost: %v %v", s, ok)
	}
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	if v, ok := e.View("A"); !ok || !v.State.Terminal() {
		t.Fatalf("retained root disturbed by later applies: %v %v", v, ok)
	}
	if s2, ok := e.Snapshot("A"); !ok || s2.Counts != s.Counts || len(s2.Descendants) != 1 {
		t.Fatalf("retained root snapshot changed: %v %v", s2, ok)
	}
	coreTestApply(t, e, Event{Type: EventRelease, Root: "A"})
	if _, ok := e.View("A"); ok {
		t.Fatal("released root still viewable")
	}
	coreTestReject(t, e, Event{Type: EventRelease, Root: "A"}, ErrReleased)
	coreTestReject(t, e, Event{Type: EventStopRequested, Node: "A.1"}, ErrReleased)
	coreTestReject(t, e, Event{Type: EventStopRequested, Node: "A.9"}, ErrReleased)
	coreTestReject(t, e, Event{Type: EventSubmit, Root: "A", Spec: coreTestBatch(ModeParallel, 0)}, ErrDuplicateRoot)
	coreTestReject(t, e, Event{Type: EventStopRequested, Node: "ZZ.1"}, ErrUnknownNode)
	if v, ok := e.View("B.1"); !ok || v.State != StateStarting {
		t.Fatalf("unrelated root disturbed by release: %v %v", v, ok)
	}
}

// Catches a retirement that drops the cursor translation: after the first
// root retires, the next admission must start at the surviving root the
// unretired engine would have picked. Every finished leaf below is derived
// from the previous Apply's Start command. Original admission (HEAD
// admission.go): submit A admits A.1 (index 0, cursor 1); finishing A.1
// admits B.1 (scan 1%3=1, cursor 2) and retires A (index 0 < 2); the
// original engine scans index 2 next and admits C.1, while an untranslated
// cursor restarts at the shifted head and admits B.2.
func TestCoreRoundRobinOrderSurvivesRetirement(t *testing.T) {
	e := coreTestEngine(t, 1)
	submitA := coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask("")))
	coreTestSubmit(t, e, "C", coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask("")))
	if len(submitA.Commands) != 1 || submitA.Commands[0].Node != "A.1" {
		t.Fatalf("submit A commands %v", submitA.Commands)
	}
	tr := finishAdmitted(t, e, submitA.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "B.1" {
		t.Fatalf("first admission %v, want B.1", tr.Commands)
	}
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.1" {
		t.Fatalf("admission after retirement %v, want C.1", tr.Commands)
	}
	// The original cursor is now 3: finishing C.1 scans 3%3=0, skips the
	// terminal A root and the running B.1, and admits B.2.
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "B.2" {
		t.Fatalf("wrap-around admission %v, want B.2", tr.Commands)
	}
	// The original cursor after B.2 is 2: finishing B.2 settles B and scans
	// 2%3=2, admitting C.2.
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.2" {
		t.Fatalf("tail admission %v, want C.2", tr.Commands)
	}
	finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(e.live) != 0 {
		t.Fatalf("live scheduling slice not empty at the end: %d", len(e.live))
	}
	if len(e.roots) != 3 {
		t.Fatalf("retained root list changed: %d", len(e.roots))
	}
}

// Cursor-translation edges. Derivations cite the ORIGINAL admission order
// (HEAD admission.go: scan starts at cursor over the full unshrunk root
// list; cursor = index+1 after each admission). Every finished leaf below
// is derived from the previous Apply's Start command, so every
// Started/Settled event carries a real node id and token.
func TestCoreRetirementCursorEdges(t *testing.T) {
	// Edge 1, retired before the cursor: A(1 task), B(2), C(2), cap 1.
	// Original: submit A admits A.1 (index 0, cursor 1); finishing A.1
	// admits B.1 (scan 1%3=1, cursor 2) and retires A (index 0 < 2). The
	// original engine scans index 2 next, so finishing B.1 must admit C.1;
	// an untranslated cursor restarts at the shifted head (2%2=0) and
	// admits B.2 instead.
	e := coreTestEngine(t, 1)
	submitA := coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask("")))
	coreTestSubmit(t, e, "C", coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask("")))
	tr := finishAdmitted(t, e, submitA.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "B.1" {
		t.Fatalf("edge 1 first admission %v, want B.1", tr.Commands)
	}
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.1" {
		t.Fatalf("edge 1 admission after retirement %v, want C.1", tr.Commands)
	}
	// The original cursor is now 3: finishing C.1 scans 3%3=0, skips the
	// terminal A root and the running B.1, and admits B.2.
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "B.2" {
		t.Fatalf("edge 1 wrap-around admission %v, want B.2", tr.Commands)
	}
	// The original cursor after B.2 is 2: finishing B.2 settles B and scans
	// 2%3=2, admitting C.2.
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.2" {
		t.Fatalf("edge 1 tail admission %v, want C.2", tr.Commands)
	}
	finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(e.live) != 0 || len(e.roots) != 3 {
		t.Fatalf("edge 1 live %d roots %d at the end", len(e.live), len(e.roots))
	}

	// Edge 2, retired immediately before the cursor with two further live
	// roots holding pending tasks: A(g), B(1 plain task), C(g), D(g), cap 2,
	// ByGroup g:1. Original: submit A admits A.1 (index 0, cursor 1), submit
	// B admits B.1 (index 1, cursor 2); C and D stay pending because group g
	// is full. Stopping and settling the running B.1 settles B; no admission
	// fires (C and D are group-blocked), the cursor stays 2, and retiring B
	// - the entry immediately before that cursor - leaves live [A,C,D]
	// translated to cursor 1. Finishing A.1 frees group g; the original
	// engine scans index 2 and admits C.1, and the translated cursor
	// 1%3=1 admits C.1 as well. An untranslated cursor 2 (2%3=2) or an
	// off-by-one kept+1 would admit D.1 and fail.
	e, err := NewEngine(Limits{MaxConcurrent: 2, ByGroup: map[string]int{"g": 1}, MaxDepth: 8, MaxNodes: 100})
	if err != nil {
		t.Fatal(err)
	}
	gTask := func() Spec {
		return coreTestBatch(ModeParallel, 0, Spec{Task: &TaskSpec{Kind: "controlled", Group: "g"}})
	}
	submitA = coreTestSubmit(t, e, "A", gTask())
	submitB := coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "C", gTask())
	coreTestSubmit(t, e, "D", gTask())
	if len(submitA.Commands) != 1 || len(submitB.Commands) != 1 {
		t.Fatalf("edge 2 submit commands %v / %v", submitA.Commands, submitB.Commands)
	}
	coreTestApply(t, e, Event{Type: EventStopRequested, Node: submitB.Commands[0].Node})
	stopB := submitB.Commands[0]
	coreTestApply(t, e, Event{Type: EventControlReported, Node: stopB.Node, Token: stopB.Token, Op: ControlOpStop})
	finishAdmitted(t, e, stopB, StateCancelled)
	if len(e.live) != 3 || len(e.roots) != 4 {
		t.Fatalf("edge 2 live %d roots %d after B retired", len(e.live), len(e.roots))
	}
	tr = finishAdmitted(t, e, submitA.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.1" {
		t.Fatalf("edge 2 admission %v, want C.1 (an untranslated or off-by-one cursor would pick D.1)", tr.Commands)
	}
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(e.live) != 0 || len(e.roots) != 4 {
		t.Fatalf("edge 2 live %d roots %d at the end", len(e.live), len(e.roots))
	}

	// Edge 2b, a mid-list retirement with three blocked survivors around
	// the translated cursor: A, B, C, D one plain task each, cap 1.
	// ORIGINAL (pre-change) engine, for comparison: admission scans the
	// unshrunk e.roots [A,B,C,D] and nothing is ever removed from it, so
	// after the same events the cursor is still 2 and the decisive
	// admission scans from index 2: C is eligible there, so the original
	// admits C.1 as well. The expectation below (C.1) therefore equals the
	// original behaviour, derived independently of the translation code.
	//
	// Current engine (admission scans e.live; retirement happens at the end
	// of the Apply, cursor translated to the number of survivors before the
	// old cursor), step by step:
	//   submit A          -> A.1 admitted at index 0, cursor 1, active 1.
	//   submit B, C, D    -> pending (capacity), cursor stays 1.
	//   reject A.1        -> A.1 pending, blocked[""] = gen 0; admit from
	//                        cursor 1 finds every leaf blocked, cursor 1.
	//   capacity signal   -> gen[""] = 1, unblocks; admit from 1%4=1
	//                        admits B.1 (cursor 2, active 1 = cap).
	//   reject B.1        -> B.1 pending, authorized 1 == gen 1, so
	//                        blocked[""] = 1; admit from cursor 2 finds C,
	//                        D, A and B blocked, cursor stays 2.
	//   stop B            -> pending B.1 cancels to terminal, B settles;
	//                        no admission (all blocked); B retires:
	//                        live [A,C,D], translated cursor = survivors
	//                        before 2 = 1.
	//   capacity signal   -> gen[""] = 2 unblocks. The decisive admission
	//                        has room for exactly one leaf (cap 1): from
	//                        the translated cursor 1%3=1 it admits C.1.
	//                        kept-1 (0) admits A.1; kept+1 (2) and an
	//                        untranslated cursor (2%3=2) both admit D.1.
	//                        Every wrong candidate therefore fails; kept+1
	//                        and an untranslated cursor are indistinguishable
	//                        from each other (both pick D.1); kept-1 is
	//                        distinct.
	e = coreTestEngine(t, 1)
	submitA = coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "C", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "D", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestApply(t, e, Event{Type: EventStartRejected, Node: submitA.Commands[0].Node, Token: submitA.Commands[0].Token, Reason: RejectCapacity})
	tr = coreTestApply(t, e, Event{Type: EventCapacityAvailable, Group: ""})
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "B.1" {
		t.Fatalf("edge 2b setup admission %v, want B.1", tr.Commands)
	}
	coreTestApply(t, e, Event{Type: EventStartRejected, Node: tr.Commands[0].Node, Token: tr.Commands[0].Token, Reason: RejectCapacity})
	coreTestApply(t, e, Event{Type: EventStopRequested, Node: "B"})
	tr = coreTestApply(t, e, Event{Type: EventCapacityAvailable, Group: ""})
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.1" {
		t.Fatalf("edge 2b admission %v, want C.1 (kept-1 would pick A.1, kept+1 and an untranslated cursor D.1)", tr.Commands)
	}
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "D.1" {
		t.Fatalf("edge 2b follow-up admission %v, want D.1", tr.Commands)
	}
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "A.1" {
		t.Fatalf("edge 2b tail admission %v, want A.1", tr.Commands)
	}
	finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(e.live) != 0 || len(e.roots) != 4 {
		t.Fatalf("edge 2b live %d roots %d at the end", len(e.live), len(e.roots))
	}

	// Edge 3, retired after the cursor: A..D one task each, cap 1. Original:
	// submit A admits A.1 (index 0, cursor 1); finishing A.1 admits B.1
	// (scan 1%4=1) and retires A, leaving the translated live [B,C,D] at
	// cursor 1. Stopping the still-pending D settles it at index 2 - behind
	// the cursor - and that removal must not shift the scan: the original
	// engine scans from cursor 2 and admits C.1 when B.1 finishes; the
	// translated live [B,C] cursor 1 scans 1%2=1 and admits C.1 too.
	e = coreTestEngine(t, 1)
	submitA = coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "C", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "D", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	tr = finishAdmitted(t, e, submitA.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "B.1" {
		t.Fatalf("edge 3 first admission %v, want B.1", tr.Commands)
	}
	coreTestApply(t, e, Event{Type: EventStopRequested, Node: "D"})
	if len(e.live) != 2 || len(e.roots) != 4 {
		t.Fatalf("edge 3 live %d roots %d after D stopped", len(e.live), len(e.roots))
	}
	if v, ok := e.View("D.1"); !ok || !v.State.Terminal() || v.Attempts != 0 {
		t.Fatalf("edge 3 stopped leaf %+v %v", v, ok)
	}
	tr = finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.1" {
		t.Fatalf("edge 3 admission after D retired %v, want C.1", tr.Commands)
	}
	finishAdmitted(t, e, tr.Commands[0], StateCompleted)
	if len(e.live) != 0 || len(e.roots) != 4 {
		t.Fatalf("edge 3 live %d roots %d at the end", len(e.live), len(e.roots))
	}

	// Edge 4, several roots retiring in one event: with cap 1 only A.1 is
	// admitted (cursor 1); B and C are all-pending. HostClosing settles and
	// retires both B and C in a single Apply while A stays live cancelling.
	// Cursor equivalence is unobservable here - admission is disabled while
	// closing - so this scenario pins the retirement itself: both pending
	// roots leave the live set in one Apply, e.roots keeps all three roots,
	// and finishing A.1 still reaches Final.
	e = coreTestEngine(t, 1)
	submitA = coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "C", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	tr = coreTestApply(t, e, Event{Type: EventHostClosing})
	if len(tr.Commands) != 1 || tr.Commands[0].Type != CommandStopLeaf || tr.Commands[0].Node != "A.1" {
		t.Fatalf("edge 4 closing commands %v", tr.Commands)
	}
	if len(e.live) != 1 || len(e.roots) != 3 {
		t.Fatalf("edge 4 live %d roots %d after the multi-retirement event", len(e.live), len(e.roots))
	}
	if _, ok := e.View("B"); !ok || !e.nodes["B"].view.State.Terminal() {
		t.Fatal("edge 4 retired root B lost or not terminal")
	}
	tr = finishAdmitted(t, e, submitA.Commands[0], StateCompleted)
	if !tr.Final || !e.final {
		t.Fatalf("edge 4 final not reached: %+v", tr)
	}
	if len(e.live) != 0 || len(e.roots) != 3 {
		t.Fatalf("edge 4 live %d roots %d after final", len(e.live), len(e.roots))
	}
}

// Decision-queue lifecycle: once every queued leaf is decided, terminal or
// released, the persistent queue retains nothing - decided-false skips and
// nil-program leaves drop at their one evaluation, a decided-true latch
// drops after its single evaluation even though the leaf stays pending, and
// cause-latched leaves drop at their settle even with nothing due. Release
// leaves no entries behind either.
func TestCoreDecisionQueueDropsEntriesAfterClosureAndRelease(t *testing.T) {
	e := coreTestEngine(t, 2)
	coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0,
		logicTestTaskIf("a", logicTestStrptr("false")), logicTestTask("b", "a")))
	if len(e.pending) != 0 || e.pendingDue != 0 {
		t.Fatalf("skip closure kept %d queue entries", len(e.pending))
	}
	if b, _ := e.View("A"); !b.State.Terminal() {
		t.Fatalf("skip-closed root %+v", b)
	}

	e = coreTestEngine(t, 2)
	var evals []ID
	e.decisions = &decisionInstrument{observe: func(id ID, _ logic.Outcome, _ string) { evals = append(evals, id) }}
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0,
		logicTestTaskIf("c", logicTestStrptr("true")), logicTestTask("d", "c")))
	if len(e.pending) != 1 {
		t.Fatalf("undecided consumer should stay queued, got %d", len(e.pending))
	}
	if e.pendingDue != 0 {
		t.Fatalf("dormant entry marked due: %d", e.pendingDue)
	}
	tr := coreTestFinish(t, e, "B.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Type != CommandStartLeaf || tr.Commands[0].Node != "B.2" {
		t.Fatalf("finishing the decided-true producer c should wake d, got %v", tr.Commands)
	}
	// c's decided-true entry dropped at its single evaluation; production
	// reevaluates due d in the same Apply, latches it, admits it and drains
	// ready+pending before returning; B.1/B.2 each evaluated once.
	if v, _ := e.View("B.2"); v.State != StateStarting || v.Attempts != 1 {
		t.Fatalf("expected B.2 starting with one attempt, got %+v", v)
	}
	if len(e.pending) != 0 || len(e.ready) != 0 || e.pendingDue != 0 {
		t.Fatalf("decided-true admission left queue state (%d/%d/%d)", len(e.pending), len(e.ready), e.pendingDue)
	}
	if len(evals) != 2 || evals[0] != "B.1" || evals[1] != "B.2" {
		t.Fatalf("expected one evaluation each of B.1 and B.2, got %v", evals)
	}
	coreTestFinish(t, e, "B.2", StateCompleted)
	if len(e.pending) != 0 || len(e.ready) != 0 || e.pendingDue != 0 {
		t.Fatalf("decided-true latch retained queue state (%d/%d/%d)", len(e.pending), len(e.ready), e.pendingDue)
	}

	e = coreTestEngine(t, 2)
	coreTestSubmit(t, e, "C", coreTestBatch(ModeParallel, 0,
		logicTestTask("x"), logicTestTask("y", "x")))
	// x's nil-program entry drops at its Submit-time evaluation; y stays
	// queued, dormant, waiting for x.
	if len(e.pending) != 1 || e.pendingDue != 0 {
		t.Fatalf("open consumer should stay queued dormant, got %d due %d", len(e.pending), e.pendingDue)
	}
	coreTestApply(t, e, Event{Type: EventStopRequested, Node: "C"})
	if len(e.pending) != 0 || len(e.ready) != 0 || e.pendingDue != 0 {
		t.Fatalf("cause-latched leaves retained queue state (%d/%d/%d)", len(e.pending), len(e.ready), e.pendingDue)
	}
	// C.1 is still active (cancelling) after the stop; settle it so root C
	// reaches a terminal state before the release.
	coreTestFinish(t, e, "C.1", StateCancelled)
	if b, _ := e.View("C"); !b.State.Terminal() {
		t.Fatalf("root C should be terminal after C.1 settles cancelled, got %+v", b)
	}
	if len(e.pending) != 0 || len(e.ready) != 0 {
		t.Fatalf("terminal root kept queue state (%d/%d)", len(e.pending), len(e.ready))
	}
	coreTestApply(t, e, Event{Type: EventRelease, Root: "C"})
	if len(e.pending) != 0 {
		t.Fatalf("released root kept %d queue entries", len(e.pending))
	}

	// Exact-identity removal: with three uniquely ranked entries in the
	// ready subset, removeReady must drop exactly the addressed entry —
	// never the next-ranked one — keeping order, due flags and pendingDue
	// consistent; dequeue must likewise drop exactly the pending entry.
	e = coreTestEngine(t, 2)
	nodes := make([]*treeNode, 3)
	for i := range nodes {
		nodes[i] = &treeNode{view: NodeView{ID: ID(fmt.Sprintf("Q.%d", i+1)), Root: "Q", Ordinal: i + 1, State: StatePending}}
		nodes[i].q = &queueEntry{n: nodes[i], rank: i + 1, due: true}
		e.pending = append(e.pending, nodes[i].q)
		e.ready = append(e.ready, nodes[i].q)
	}
	e.pendingDue = 3

	mid, last, first := nodes[1].q, nodes[2].q, nodes[0].q
	e.removeReady(mid) // remove the middle
	if len(e.ready) != 2 || e.ready[0] != first || e.ready[1] != last {
		t.Fatalf("middle removal left wrong ready set: %v", e.ready)
	}
	if mid.due || !first.due || !last.due || e.pendingDue != 2 {
		t.Fatalf("middle removal flags wrong: mid %v first %v last %v due %d", mid.due, first.due, last.due, e.pendingDue)
	}
	e.removeReady(last) // remove the (new) last
	if len(e.ready) != 1 || e.ready[0] != first {
		t.Fatalf("last removal left wrong ready set: %v", e.ready)
	}
	if last.due || !first.due || e.pendingDue != 1 {
		t.Fatalf("last removal flags wrong: last %v first %v due %d", last.due, first.due, e.pendingDue)
	}
	if len(e.pending) != 3 || e.pending[0] != first || e.pending[1] != mid || e.pending[2] != last {
		t.Fatalf("ready removals must not disturb pending: %v", e.pending)
	}

	// Exact pending removal through dequeue: drop the still-queued first
	// entry's node entirely and confirm only it leaves pending.
	e.dequeue(nodes[0])
	if len(e.pending) != 2 || e.pending[0] != mid || e.pending[1] != last || nodes[0].q != nil {
		t.Fatalf("dequeue removed the wrong pending entry: %v", e.pending)
	}
	if len(e.ready) != 0 || e.pendingDue != 0 {
		t.Fatalf("dequeue left ready state (%d/%d)", len(e.ready), e.pendingDue)
	}
}

// logicTestIfOfLen builds a valid If source of exactly n bytes: whitespace
// padding before the literal true, which the parser accepts as-is and which
// the versioned wire preserves byte-for-byte.
func logicTestIfOfLen(n int) *string {
	return logicTestStrptr(strings.Repeat(" ", n-len("true")) + "true")
}

// TestEngineDefinitionBytesCeiling verifies engine-level transfer of the
// definition-byte ceiling: Bind measures the exact versioned wire of the
// whole submitted set itself, and the engine must not pre-charge the same
// definitions as cumulative usage (which would double-count and reject
// valid under-limit sets).
func TestEngineDefinitionBytesCeiling(t *testing.T) {
	mk := func(t *testing.T, e *Engine, ifLen, count int) {
		t.Helper()
		items := make([]Spec, count)
		for i := range items {
			items[i] = logicTestTaskIf("", logicTestIfOfLen(ifLen))
		}
		coreTestSubmit(t, e, ID(fmt.Sprintf("R%d", ifLen)), coreTestBatch(ModeParallel, 0, items...))
	}

	// Fresh Submit, just under the ceiling: 128 x 1900-byte Ifs (~244KiB
	// wire) must be accepted. With the old engine accounting the same
	// aggregate was also passed as cumulative usage, so the set was
	// rejected despite fitting.
	mk(t, func() *Engine {
		e, err := NewEngine(Limits{MaxConcurrent: 1, MaxDepth: 8, MaxNodes: 1000})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}(), 1900, 128)

	// Overflow stays rejected: 128 x 2KiB Ifs put the wire above the
	// 256KiB ceiling, and the ceiling must not weaken.
	e, err := NewEngine(Limits{MaxConcurrent: 1, MaxDepth: 8, MaxNodes: 1000})
	if err != nil {
		t.Fatal(err)
	}
	over := make([]Spec, 128)
	for i := range over {
		over[i] = logicTestTaskIf("", logicTestIfOfLen(2048))
	}
	coreTestReject(t, e, Event{Type: EventSubmit, Root: "ROVER", Spec: coreTestBatch(ModeParallel, 0, over...)}, ErrInvalidSpec)

	// Add onto a legacy (non-logic) parent binds exactly the staged defs
	// with no prior usage; the same one-count rule must accept a
	// just-under set here too.
	e2, err := NewEngine(Limits{MaxConcurrent: 1, MaxDepth: 8, MaxNodes: 1000})
	if err != nil {
		t.Fatal(err)
	}
	coreTestSubmit(t, e2, "RADD", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	add := make([]Spec, 128)
	for i := range add {
		add[i] = logicTestTaskIf("", logicTestIfOfLen(1900))
	}
	coreTestApply(t, e2, Event{Type: EventAdd, Parent: "RADD", Items: add})
}
