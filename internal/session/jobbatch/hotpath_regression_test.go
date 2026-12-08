package jobbatch

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
)

// The feed is a ring: an overflowing append overwrites the oldest slot and
// advances start instead of shifting the whole slice.
func TestRunnerObservationFeedRingRotatesAfterOverflow(t *testing.T) {
	r := &Runner{feed: runnerFeed{retention: 3, changed: make(chan struct{})}}
	for i := 0; i < 5; i++ {
		r.appendRecords([]Record{{Sequence: uint64(i + 1), Type: RecordCapacityAvailable}}, false)
	}
	if r.feed.start != 2 {
		t.Fatalf("ring start after overflow = %d, want 2", r.feed.start)
	}
	page, err := r.Events(t.Context(), 3)
	if err != nil || len(page.Records) != 3 || page.Oldest != 3 || page.Records[0].Cursor != 3 || page.Records[2].Cursor != 5 {
		t.Fatalf("retained page = %+v, err %v", page, err)
	}
}

// Differential against the shifting-slice model the ring replaced: after every
// append, every cursor reads the same page (records, Next, Head) or the same gap.
func TestRunnerObservationFeedMatchesShiftSemantics(t *testing.T) {
	for _, retention := range []int{1, 3} {
		t.Run(fmt.Sprintf("retention_%d", retention), func(t *testing.T) {
			r := &Runner{feed: runnerFeed{retention: retention, changed: make(chan struct{})}}
			var want []Record
			for i := 0; i < 8; i++ {
				record := Record{Sequence: uint64(i + 1), Type: RecordCapacityAvailable}
				r.appendRecords([]Record{record}, false)
				record.Cursor = uint64(i + 1)
				if len(want) == retention {
					want = want[1:]
				}
				want = append(want, record)
				for cursor := uint64(1); cursor <= uint64(i+1); cursor++ {
					page, err := r.Events(t.Context(), cursor)
					if cursor < want[0].Cursor {
						if err != ErrGap || page.Oldest != want[0].Cursor || page.Next != want[0].Cursor {
							t.Fatalf("retention=%d cursor=%d gap page=%+v err=%v", retention, cursor, page, err)
						}
						continue
					}
					wantRecords := want[int(cursor-want[0].Cursor):]
					if err != nil || !reflect.DeepEqual(page.Records, wantRecords) ||
						page.Next != want[len(want)-1].Cursor+1 || page.Head != uint64(i+1) {
						t.Fatalf("retention=%d cursor=%d page=%+v err=%v, want records %+v", retention, cursor, page, err, wantRecords)
					}
				}
			}
		})
	}
}

func TestRunnerObservationFeedGap(t *testing.T) {
	r := &Runner{feed: runnerFeed{retention: 2, changed: make(chan struct{})}}
	for i := 0; i < 4; i++ {
		r.appendRecords([]Record{{Type: RecordCapacityAvailable}}, false)
	}
	page, err := r.Events(t.Context(), 1)
	if err != ErrGap || page.Oldest != 3 || page.Next != 3 || len(page.Records) != 0 {
		t.Fatalf("gap page = %+v, err %v", page, err)
	}
}

// logicWireItemBytes mirrors the pure component's versioned wire shape
// (fixed order id, needs, if; envelope {"v":1,"items":[...]}), so the byte
// ceiling fixture below constructs exact limit-1/limit/limit+1 aggregates.
// bind_test.go pins the shape itself against encoding/json.
func logicWireItemBytes(name string, needs bool, ifLen int) int {
	n := len(`{"id":`) + len(name) + 2
	if needs {
		n += len(`,"needs":["g01"]`)
	}
	if ifLen >= 0 {
		n += len(`,"if":`) + ifLen + 2
	}
	return n + 1
}

// logicWireBatchBytes measures one 70-leaf child batch: the first leaf is
// the named producer g01 with an implicit guard ({"id":"g01"} exactly), the
// rest need g01 and carry a guard of the given source length.
func logicWireBatchBytes(ifLens []int) int {
	n := len(`{"v":1,"items":[`) + len(`]}`)
	for i := range ifLens {
		if i > 0 {
			n++
		}
		if i == 0 {
			n += logicWireItemBytes("g01", false, -1)
			continue
		}
		n += logicWireItemBytes(fmt.Sprintf("g%02d", i+1), true, ifLens[i])
	}
	return n
}

// logicTestPadSrc returns a legal predicate of exactly l bytes: a status
// comparison padded with trailing whitespace the lexer skips.
func logicTestPadSrc(l int) *string {
	const base = "needs.g01.result == 'completed'"
	s := base + strings.Repeat(" ", l-len(base))
	return &s
}

func logicTestPadLeaf(name string, l int) Spec {
	return logicTestTaskIf(name, logicTestPadSrc(l), "g01")
}

func logicTestPadBatch(rest []int) Spec {
	items := []Spec{logicTestTask("g01")}
	for i, l := range rest {
		items = append(items, logicTestPadLeaf(fmt.Sprintf("g%02d", i+2), l))
	}
	return Spec{Batch: &BatchSpec{Mode: ModeParallel, Items: items}}
}

// B1 per-ROOT definition-byte ceiling, nested Add included (joint plan row
// 08): parallel child batches of 70 leaves with ~2 KiB guards are appended
// until the root aggregate sits at exactly limit-1 and limit (accepted, and
// the engine's own per-root accounting equals the wire sum) and limit+1
// (rejected with limit_definition_bytes; engine state, node set and budget
// untouched, and a later valid Add lands on the next ordinal with no gap).
func TestEngineLogicPerRootDefinitionByteCeiling(t *testing.T) {
	const leaves = 70
	const base = 1000
	// Three full base batches install first; the boundary batch then fills
	// the exact remainder of logic.Bind's own wire accounting, so the
	// aggregate sits at limit-1/limit (accepted, the engine's per-root
	// accounting equals the wire sum) and limit+1 (rejected with
	// limit_definition_bytes; state, node set and budget untouched, and a
	// later valid Add lands on the next ordinal — no gap). Every boundary
	// guard stays a legal (<= 2048-byte) predicate expression.
	first := logicWireItemBytes("g01", false, -1)
	fixed := len(`{"v":1,"items":[`) + len(`]}`) + (leaves - 1) + first + (leaves-1)*(len(`{"id":`)+len("g01")+2+len(`,"needs":["g01"]`)+len(`,"if":`)+2+1)
	full := fixed + base*(leaves-1)
	const batches = 3
	installed := batches * full
	if limitGuards := logic.MaxDefinitionBytes - installed - fixed; limitGuards <= 0 || limitGuards > (leaves-1)*2048 {
		t.Fatalf("boundary guard budget %d out of range", limitGuards)
	}
	cases := []struct {
		name   string
		target int
		wantOK bool
	}{
		{"limit_minus_one", logic.MaxDefinitionBytes - 1, true},
		{"limit", logic.MaxDefinitionBytes, true},
		{"limit_plus_one", logic.MaxDefinitionBytes + 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sum := tc.target - installed - fixed // guard-byte sum of the boundary batch's 69 guards
			if sum <= 0 || sum > (leaves-1)*2048 {
				t.Fatalf("boundary guard sum %d out of range", sum)
			}
			per := sum / (leaves - 1)
			rem := sum % (leaves - 1)
			lens := make([]int, leaves-1)
			for i := range lens {
				lens[i] = per
				if i < rem {
					lens[i]++
				}
			}
			for _, l := range lens {
				if l > 2048 {
					t.Fatalf("guard %d exceeds per-expression ceiling", l)
				}
			}
			if got := logicWireBatchBytes(append([]int{0}, lens...)); got != tc.target-installed {
				t.Fatalf("wire helper total %d, want %d", got, tc.target-installed)
			}
			e, err := NewEngine(Limits{MaxConcurrent: 4096, MaxDepth: 8, MaxNodes: 4096})
			if err != nil {
				t.Fatal(err)
			}
			submitItems := make([]int, leaves-1)
			for i := range submitItems {
				submitItems[i] = base
			}
			if _, err := e.Apply(Event{Type: EventSubmit, Root: "R", Spec: Spec{Batch: &BatchSpec{Mode: ModeParallel, Items: []Spec{logicTestPadBatch(submitItems)}}}}); err != nil {
				t.Fatal(err)
			}
			if e.nodes["R"].logicBytes != full {
				t.Fatalf("submit accounting %d, want %d", e.nodes["R"].logicBytes, full)
			}
			for i := 0; i < batches-1; i++ {
				if _, err := e.Apply(Event{Type: EventAdd, Parent: "R", Items: []Spec{logicTestPadBatch(submitItems)}}); err != nil {
					t.Fatal(err)
				}
			}
			if e.nodes["R"].logicBytes != installed {
				t.Fatalf("append accounting %d, want %d", e.nodes["R"].logicBytes, installed)
			}
			_, err = e.Apply(Event{Type: EventAdd, Parent: "R", Items: []Spec{logicTestPadBatch(lens)}})
			if tc.wantOK {
				if err != nil {
					t.Fatalf("add at %d rejected: %v", tc.target, err)
				}
				if e.nodes["R"].logicBytes != tc.target {
					t.Fatalf("aggregate %d, want exactly %d", e.nodes["R"].logicBytes, tc.target)
				}
				if len(e.nodes) != 1+batches+1+leaves*(batches+1) {
					t.Fatalf("node count %d", len(e.nodes))
				}
				return
			}
			if !errors.Is(err, ErrInvalidSpec) {
				t.Fatalf("add at %d: err %v", tc.target, err)
			}
			var d *logic.Diagnostic
			if !errors.As(err, &d) || d.Code != "limit_definition_bytes" {
				t.Fatalf("diagnostic %+v", d)
			}
			if e.nodes["R"].logicBytes != installed || len(e.nodes) != 1+batches+leaves*batches {
				t.Fatalf("rejected add leaked state: bytes %d nodes %d", e.nodes["R"].logicBytes, len(e.nodes))
			}
			// The failed Add consumed nothing: a small valid Add still lands
			// on the next free ordinal — no gap.
			tr, err := e.Apply(Event{Type: EventAdd, Parent: "R", Items: []Spec{coreTestTask("")}})
			if err != nil {
				t.Fatalf("follow-up add: %v", err)
			}
			if len(tr.Logic.Created) != 1 || tr.Logic.Created[0].Node != "R.4" {
				t.Fatalf("follow-up delta %+v", tr.Logic.Created)
			}
		})
	}
}

// D1/D2 durable payload: the transition carries detached per-leaf
// definitions, closed decision records (outcome, reason) and the explicit
// Add creation delta; caller mutation of the returned transition can never
// alias the engine's accepted state.
func TestEngineLogicTransitionLogicPayload(t *testing.T) {
	e := coreTestEngine(t, 8)
	obs := map[ID]int{}
	e.decisions = &decisionInstrument{observe: func(id ID, _ logic.Outcome, _ string) { obs[id]++ }}
	sub := coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0,
		logicTestTask("g"), logicTestTaskIf("cd", logicTestStrptr("failure()"), "g")))
	if len(sub.Logic.Created) != 3 || sub.Logic.Created[0].Node != "R" || sub.Logic.Created[1].Node != "R.1" || sub.Logic.Created[2].Node != "R.2" {
		t.Fatalf("created %+v", sub.Logic.Created)
	}
	if len(sub.Logic.Definitions) != 2 || sub.Logic.Definitions[1].Name != "cd" || len(sub.Logic.Definitions[1].Needs) != 1 {
		t.Fatalf("definitions %+v", sub.Logic.Definitions)
	}
	if len(sub.Logic.Decisions) != 0 {
		t.Fatalf("submit decisions %+v", sub.Logic.Decisions)
	}
	// Freeze: mutating the returned transition must not touch engine state.
	sub.Logic.Definitions[1].Needs[0] = "zzz"
	sub.Logic.Created[1].Node = "R.9"
	if e.nodes["R.2"].logic.Needs[0] != "g" || e.nodes["R.1"].view.ID != "R.1" {
		t.Fatal("caller mutation aliased engine state")
	}
	// g completes -> cd closes as a skip decision with the typed reason; the
	// record is emitted exactly once, never re-emitted by later events.
	fin := coreTestFinish(t, e, "R.1", StateCompleted)
	if len(fin.Logic.Decisions) != 1 {
		t.Fatalf("decisions %+v", fin.Logic.Decisions)
	}
	d := fin.Logic.Decisions[0]
	if d.Root != "R" || d.Node != "R.2" || d.State != StateSkipped || d.Reason != reasonConditionFalse {
		t.Fatalf("decision %+v", d)
	}
	if d2 := coreTestApply(t, e, Event{Type: EventCapacityAvailable, Group: ""}); len(d2.Logic.Decisions) != 0 {
		t.Fatalf("decision re-emitted: %+v", d2.Logic.Decisions)
	}
}

// Add payload: appended logic subtrees carry their own definitions, the
// explicit direct-root list and the full created list (nested descendants
// included); the Delta bit latches only under a logic-bearing root, so a
// wholly legacy Add keeps its created IDs but writes no logic rows.
func TestEngineLogicAddDeltaPayload(t *testing.T) {
	e := coreTestEngine(t, 8)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, logicTestTask("g")))
	nested := Spec{Batch: &BatchSpec{Mode: ModeParallel, Items: []Spec{
		logicTestTask("cd"), coreTestTask(""),
	}}}
	add := coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{nested}})
	if len(add.Logic.AddRoots) != 1 || add.Logic.AddRoots[0].Node != "R.2" ||
		add.Logic.AddRoots[0].Parent != "R" || add.Logic.AddRoots[0].Ordinal != 2 {
		t.Fatalf("add roots %+v", add.Logic.AddRoots)
	}
	if len(add.Logic.Created) != 3 || add.Logic.Created[0].Node != "R.2" || add.Logic.Created[1].Node != "R.2.1" || add.Logic.Created[2].Node != "R.2.2" {
		t.Fatalf("created %+v", add.Logic.Created)
	}
	if !add.Logic.Delta {
		t.Fatal("logic Add lost the durable Delta bit")
	}
	if len(add.Logic.Definitions) != 1 || add.Logic.Definitions[0].Node != "R.2.1" {
		t.Fatalf("definitions %+v", add.Logic.Definitions)
	}
	// Legacy leaf into the already logic-bearing root: Delta latches from
	// the target branch (preexisting logicSubtree) but adds NO definition —
	// only its own Created entry is durable.
	legacyIntoLogic := coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{coreTestTask("")}})
	if !legacyIntoLogic.Logic.Delta || len(legacyIntoLogic.Logic.Definitions) != 0 ||
		len(legacyIntoLogic.Logic.Created) != 1 || legacyIntoLogic.Logic.Created[0].Node != "R.3" {
		t.Fatalf("legacy-into-logic payload %+v", legacyIntoLogic.Logic)
	}
	// Wholly legacy Add onto a legacy root: exact created list, no Delta bit.
	coreTestSubmit(t, e, "L", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	legacy := coreTestApply(t, e, Event{Type: EventAdd, Parent: "L", Items: []Spec{coreTestTask("")}})
	if legacy.Logic.Delta || len(legacy.Logic.AddRoots) != 1 || legacy.Logic.AddRoots[0].Node != "L.2" ||
		len(legacy.Logic.Created) != 1 || len(legacy.Logic.Definitions) != 0 || len(legacy.Logic.Decisions) != 0 {
		t.Fatalf("legacy add payload %+v", legacy.Logic)
	}
}

// S1 pair (starting x skipped): the first producer is Starting while the
// second producer's false-predicate skip lands; the consumer waiting on both
// must stay undecided (no evaluation, no skip) until the first producer is
// terminal.
func TestEngineLogicStartingPairNotSkippedEarly(t *testing.T) {
	e := coreTestEngine(t, 8)
	obs := map[ID]int{}
	e.decisions = &decisionInstrument{observe: func(id ID, _ logic.Outcome, _ string) { obs[id]++ }}
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0,
		logicTestTask("g"),
		logicTestTask("hf"), logicTestTaskIf("h", logicTestStrptr("false"), "hf"),
		logicTestTaskIf("cd", nil, "g", "h")))
	// R.1 stays StateStarting here (S1 Starting×Skipped fixture): no
	// EventStarted is applied; coreTestFinish below applies it itself just
	// before settling R.1.
	coreTestFinish(t, e, "R.2", StateFailed) // h skips on its false predicate; g still starting
	if v, _ := e.View("R.4"); v.State != StatePending || v.Outcome.Code != "" {
		t.Fatalf("consumer decided early: %+v", v)
	}
	if obs["R.4"] != 0 {
		t.Fatalf("consumer evaluated %d times before both needs were terminal", obs["R.4"])
	}
	fin := coreTestFinish(t, e, "R.1", StateCompleted)
	if obs["R.4"] != 1 {
		t.Fatalf("consumer evaluations %d, want exactly 1", obs["R.4"])
	}
	if len(fin.Logic.Decisions) != 1 || fin.Logic.Decisions[0].Node != "R.4" || fin.Logic.Decisions[0].Reason != reasonNeedsNotSuccessful {
		t.Fatalf("decisions %+v", fin.Logic.Decisions)
	}
}

// P1/qlinear drain linearity: one Submit of N simultaneously-ready logic
// leaves (nested sibling batches of at most logic.MaxItems definitions, so
// the 256-item binder cap holds for N=1024; each leaf carries a real legal
// `if: "true"` predicate with no needs, so the evaluator runs and the
// observe hook fires for every leaf) must move O(N) elements across BOTH
// queues, not one slice shift per removal. The pre-change head-shift
// implementation moves N(N-1)/2 per queue — combined N(N-1): 4032 for
// N=64, 1047552 for N=1024 — so the <=2N combined bound is red there and
// green here. The evaluation counter proves the pass really processed
// every leaf (non-vacuous), and order/decisions stay exact.
func TestEngineLogicDrainPassMovesLinear(t *testing.T) {
	for _, n := range []int{64, 1024} {
		t.Run(fmt.Sprintf("leaves_%d", n), func(t *testing.T) {
			e, err := NewEngine(Limits{MaxConcurrent: 4096, MaxDepth: 8, MaxNodes: 4096})
			if err != nil {
				t.Fatal(err)
			}
			evaluated := 0
			e.decisions = &decisionInstrument{observe: func(ID, logic.Outcome, string) { evaluated++ }}
			var items []Spec
			for first := 1; first <= n; first += logic.MaxItems {
				last := first + logic.MaxItems - 1
				if last > n {
					last = n
				}
				group := make([]Spec, 0, last-first+1)
				for i := first; i <= last; i++ {
					group = append(group, logicTestTaskIf(fmt.Sprintf("g%04d", i), logicTestStrptr("true")))
				}
				items = append(items, coreTestBatch(ModeParallel, 0, group...))
			}
			if _, err := e.Apply(Event{Type: EventSubmit, Root: "R", Spec: Spec{Batch: &BatchSpec{Mode: ModeParallel, Items: items}}}); err != nil {
				t.Fatal(err)
			}
			if evaluated != n {
				t.Fatalf("evaluations %d, want exactly %d", evaluated, n)
			}
			combined := e.decisions.readyMoves + e.decisions.pendingMoves
			if combined > 2*n {
				t.Fatalf("drain moved %d queue elements (ready %d + pending %d) for %d leaves, want <= %d",
					combined, e.decisions.readyMoves, e.decisions.pendingMoves, n, 2*n)
			}
			// Every leaf decided exactly once and admitted in pre-order
			// (root R -> group g -> leaf i): order preservation and the
			// queue lifecycle are intact.
			last := uint64(0)
			for g := 1; g*logic.MaxItems < n+logic.MaxItems; g++ {
				first := (g-1)*logic.MaxItems + 1
				last_ := first + logic.MaxItems - 1
				if last_ > n {
					last_ = n
				}
				for i := first; i <= last_; i++ {
					ordinal := i - first + 1
					v, ok := e.View(ID(fmt.Sprintf("R.%d.%d", g, ordinal)))
					if !ok || v.State != StateStarting || v.Token <= last {
						t.Fatalf("leaf R.%d.%d diverged: %+v (token order from %d)", g, ordinal, v, last)
					}
					last = v.Token
				}
			}
			if len(e.ready) != 0 || e.pendingDue != 0 || len(e.pending) != 0 {
				t.Fatalf("queue lifecycle after drain: ready %d due %d pending %d", len(e.ready), e.pendingDue, len(e.pending))
			}
		})
	}
}

// P1/qlinear revert check (recorded, never left in source): restoring the
// pre-change drain — per-entry removeReady AND dequeue head-shifts inside
// the pass loop (`for i := 0; i < len(e.ready);` with the shifts in
// removeReady and dequeue) — makes THIS test red by hand-trace: for N
// simultaneously ready leaves each queue moves sum_{k=1..N}(k-1) =
// N(N-1)/2 elements, so the combined counter reads N(N-1), i.e. 4032 > 128
// for N=64 and 1047552 > 2048 for N=1024, failing the <=2N bound (the
// ready-only revert alone is already red: 2016 > 128 and 523776 > 2048).
// The empirical red run is UNVERIFIED because this task forbids go test;
// only the arithmetic is asserted.

// P3 legacy zero-work: a wholly legacy Add skips refreshAddLogic's staged
// pre-scan entirely (addScan stays 0 — the counter sits inside the staged
// loop, so any scan shows), and no-logic terminal events append no facts
// (factAppends stays 0); a logic root's producer settlement appends exactly
// one fact, proving the counters are wired and non-vacuous.
func TestEngineLogicLegacyEventsZeroScanAndFactWork(t *testing.T) {
	e := coreTestEngine(t, 8)
	inst := &decisionInstrument{}
	e.decisions = inst
	coreTestSubmit(t, e, "L", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "L", Items: []Spec{
		coreTestTask(""),
		{Batch: &BatchSpec{Mode: ModeSequential, Items: []Spec{coreTestTask("")}}},
	}})
	if inst.addScan != 0 {
		t.Fatalf("legacy Add inspected %d staged children", inst.addScan)
	}
	coreTestFinish(t, e, "L.1", StateCompleted) // legacy terminal fact: none
	coreTestFinish(t, e, "L.2", StateCompleted)
	coreTestFinish(t, e, "L.3.1", StateCompleted) // settles the whole legacy root
	if inst.factAppends != 0 {
		t.Fatalf("legacy terminal events appended %d facts", inst.factAppends)
	}
	// Same zero-work contract for a legacy SEQUENTIAL parent: a wholly
	// legacy Add targeting it must skip the staged pre-scan entirely.
	coreTestSubmit(t, e, "S", coreTestBatch(ModeSequential, 0, coreTestTask("")))
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "S", Items: []Spec{coreTestTask("")}})
	if inst.addScan != 0 {
		t.Fatalf("legacy sequential Add inspected %d staged children", inst.addScan)
	}
	// Control: the same settlement shape on a logic-bearing root appends.
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, logicTestTask("g"), logicTestTaskIf("cd", logicTestStrptr("true"), "g")))
	coreTestFinish(t, e, "R.1", StateCompleted)
	if inst.factAppends != 1 {
		t.Fatalf("logic terminal fact appended %d times, want exactly 1", inst.factAppends)
	}
	// The scan counter is wired: a logic Add inspects its staged children.
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{logicTestTask("x")}})
	if inst.addScan != 1 {
		t.Fatalf("logic Add inspected %d staged children, want exactly 1", inst.addScan)
	}
}

// Legacy branch beneath a logic-bearing root: its terminal fact must not
// wake or evaluate the logic consumer; only the declared logic producer's
// terminal fact does.
func TestEngineLogicLegacyBranchFactsSkipped(t *testing.T) {
	e := coreTestEngine(t, 8)
	obs := map[ID]int{}
	e.decisions = &decisionInstrument{observe: func(id ID, _ logic.Outcome, _ string) { obs[id]++ }}
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0,
		coreTestTask(""), // legacy branch, no logic
		logicTestTask("g"), logicTestTaskIf("cd", logicTestStrptr("failure()"), "g")))
	coreTestFinish(t, e, "R.1", StateCompleted)
	if obs["R.3"] != 0 {
		t.Fatalf("legacy branch fact evaluated consumer %d times", obs["R.3"])
	}
	coreTestFinish(t, e, "R.2", StateCompleted)
	if obs["R.3"] != 1 {
		t.Fatalf("consumer evaluations %d, want 1", obs["R.3"])
	}
}

// Release cleanup: releasing a terminal logic root retires it from the
// logic-root list exactly once; nothing re-enters.
func TestEngineLogicReleaseRetiresLogicRoot(t *testing.T) {
	e := coreTestEngine(t, 8)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, logicTestTask("g")))
	if len(e.logicLive) != 1 {
		t.Fatalf("logicLive %d", len(e.logicLive))
	}
	coreTestFinish(t, e, "R.1", StateCompleted) // Release requires a terminal root
	if len(e.logicLive) != 0 {
		t.Fatalf("settled root still live: %d", len(e.logicLive))
	}
	coreTestApply(t, e, Event{Type: EventRelease, Root: "R"})
	if len(e.logicLive) != 0 || e.nodes["R"] != nil {
		t.Fatalf("logicLive %d after release", len(e.logicLive))
	}
}

// Legacy terminal facts wake the next sequential position: a sequential root
// whose first task is wholly legacy must still decide (and admit) the
// if:true logic leaf of the parallel child at position two once the first
// task completes.
func TestEngineLogicLegacySequentialFactWakesNextPosition(t *testing.T) {
	e := coreTestEngine(t, 8)
	obs := map[ID]int{}
	e.decisions = &decisionInstrument{observe: func(id ID, _ logic.Outcome, _ string) { obs[id]++ }}
	coreTestSubmit(t, e, "R", coreTestBatch(ModeSequential, 0,
		coreTestTask(""),
		Spec{Batch: &BatchSpec{Mode: ModeParallel, Items: []Spec{
			logicTestTaskIf("leaf", logicTestStrptr("true")),
		}}}))
	if v, _ := e.View("R.2.1"); v.State != StatePending {
		t.Fatalf("first position not gated: %+v", v)
	}
	if obs["R.2.1"] != 0 {
		t.Fatalf("closed position evaluated %d times", obs["R.2.1"])
	}
	fin := coreTestFinish(t, e, "R.1", StateCompleted)
	if obs["R.2.1"] != 1 {
		t.Fatalf("leaf evaluations %d, want exactly 1", obs["R.2.1"])
	}
	v, _ := e.View("R.2.1")
	if v.State != StateStarting || v.Attempts != 1 {
		t.Fatalf("decided leaf not admitted: %+v", v)
	}
	started := false
	for _, cmd := range fin.Commands {
		started = started || cmd.Type == CommandStartLeaf && cmd.Node == "R.2.1"
	}
	if !started {
		t.Fatalf("no start command in %+v", fin.Commands)
	}
}

// Wholly legacy sequential Add: no logic scan, no binder, no graph.
func TestEngineLegacySequentialAddNoLogicWork(t *testing.T) {
	e := coreTestEngine(t, 8)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{coreTestTask(""), {Batch: &BatchSpec{Mode: ModeSequential, Items: []Spec{coreTestTask("")}}}}})
	for id, n := range e.nodes {
		if n.logic != nil || n.logicSubtree || len(n.logicMembers) != 0 || n.logicBytes != 0 {
			t.Fatalf("%s carries logic work: %+v", id, n.view)
		}
	}
}

// D3/race: two Adds colliding on one name — the first accepted event wins;
// the loser is a typed rejection that installs nothing, emits no delta and
// leaves no sequence advance or ordinal gap.
func TestEngineLogicAddNameCollisionRejectedClean(t *testing.T) {
	e := coreTestEngine(t, 8)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, logicTestTask("g")))
	before := e.sequence
	bytes := e.nodes["R"].logicBytes
	coreTestReject(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{logicTestTask("g")}}, ErrInvalidSpec)
	if e.sequence != before || len(e.nodes) != 2 || e.nodes["R"].logicBytes != bytes {
		t.Fatalf("rejected collision leaked state: seq %d nodes %d bytes %d",
			e.sequence, len(e.nodes), e.nodes["R"].logicBytes)
	}
	// The ordinal is still free: a disjoint-name Add lands on it.
	tr := coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{logicTestTask("cd", "g")}})
	if len(tr.Logic.Created) != 1 || tr.Logic.Created[0].Node != "R.2" {
		t.Fatalf("post-rejection delta %+v", tr.Logic.Created)
	}
}

// Rollback-safe byte accounting: a staged nested batch charges the pending
// pool during validation; if a later staged item fails, the whole Add —
// bytes, nodes, graph, sequence — leaves the installed root untouched, and
// the next valid Add still lands.
func TestEngineLogicRejectedAddLeavesByteBudgetUntouched(t *testing.T) {
	e, err := NewEngine(Limits{MaxConcurrent: 4096, MaxDepth: 8, MaxNodes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Apply(Event{Type: EventSubmit, Root: "R", Spec: coreTestBatch(ModeParallel, 0, logicTestTask("g"))}); err != nil {
		t.Fatal(err)
	}
	before := e.nodes["R"].logicBytes
	seq := e.sequence
	src := logicTestStrptr("needs.z.result == 'completed'" + strings.Repeat(" ", 2000))
	big := Spec{Batch: &BatchSpec{Mode: ModeParallel, Items: []Spec{
		logicTestTask("z"), logicTestTaskIf("c1", src, "z"),
	}}}
	invalid := Spec{Task: &TaskSpec{Kind: ""}} // fails build after the big batch charged
	if _, err := e.Apply(Event{Type: EventAdd, Parent: "R", Items: []Spec{big, invalid}}); err == nil {
		t.Fatal("mixed Add with invalid item accepted")
	}
	if e.nodes["R"].logicBytes != before || e.sequence != seq || len(e.nodes) != 2 {
		t.Fatalf("rejected Add leaked state: bytes %d seq %d nodes %d",
			e.nodes["R"].logicBytes, e.sequence, len(e.nodes))
	}
	tr := coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{logicTestTask("cd", "g")}})
	if len(tr.Logic.AddRoots) != 1 || tr.Logic.AddRoots[0].Node != "R.2" || len(tr.Logic.Created) != 1 {
		t.Fatalf("follow-up payload %+v", tr.Logic)
	}
	if e.nodes["R"].logicBytes <= before {
		t.Fatalf("valid Add after rejection not accounted: %d", e.nodes["R"].logicBytes)
	}
}

// D2/fault (runner): a commit-hook failure on the decision-closing
// transition faults the Runner before publication — no start is dispatched,
// no further effect escapes, and the decision is never published.
//
// KNOWN DEFECT, deliberately not asserted here (would be a false green):
// failCommit (runner_commit.go) faults, contains and replies but restores
// the Engine only for EventAdd (engineCheckpoint, taken in Runner.apply);
// for every other event — Settled included — the Engine's Apply already
// advanced e.sequence and installed the transition's nodes/decisions before
// the hook ran, and the leaked engine state is quarantined — after a commit
// request (Stop/Add/Close) fails with ErrCommitFailed and no further Apply
// can advance it — but the in-memory sequence/logic state of the failed
// non-Add transition remains advanced until the process dies.
func TestRuntimeCommitLogicDecisionFaultNoStart(t *testing.T) {
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventSettled {
			return ErrCommitFailed
		}
		return nil
	})
	var mu sync.Mutex
	var starts []ID
	r.dispatchProbe = func(l Launch) {
		mu.Lock()
		defer mu.Unlock()
		starts = append(starts, l.ID)
	}
	b := runtimeTestSubmit(t, ctx, r, "r", runtimeTestBatch(ModeParallel, NotifyAll,
		logicTestTask("g"), logicTestTaskIf("cd", logicTestStrptr("failure()"), "g")))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	a.report(Result{State: StateCompleted})
	runtimeTestReceive(t, ctx, r.Faulted())
	mu.Lock()
	defer mu.Unlock()
	// Only the producer's own legitimate start (r.1) may have been dispatched;
	// the consumer r.2 must never start behind the failed commit.
	for _, id := range starts {
		if id != "r.1" {
			t.Fatalf("dispatches after failed commit: %v", starts)
		}
	}
	select {
	case x := <-e.starts:
		t.Fatalf("start dispatched after commit fault: %+v", x)
	default:
	}
	_ = b
}

// P1 Add rollback (engine seam): a failed storage commit must leave the
// Engine exactly as it was — public views and snapshots byte-for-byte, no
// sequence advance, no leaked nodes, queues or counters — and a clean retry
// must land on the same sequence, ordinals and IDs. The four injected
// commit cuts (before first write, mid-commit, at commit, read-back) all
// restore through the same engineCheckpoint path the Runner's failCommit
// uses; the Runner-level phase injections live in the runtime test below.
func TestEngineAddCommitFaultRestoresPublicState(t *testing.T) {
	e := coreTestEngine(t, 8)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, logicTestTask("g")))
	capture := func() (uint64, map[ID]NodeView, map[ID]BatchView) {
		views, snaps := map[ID]NodeView{}, map[ID]BatchView{}
		for id := range e.nodes {
			v, _ := e.View(id)
			views[id] = v
			if b, ok := e.Snapshot(id); ok {
				snaps[id] = b
			}
		}
		return e.sequence, views, snaps
	}
	for _, cut := range []string{"before_first_write", "mid_commit", "at_commit", "read_back"} {
		t.Run(cut, func(t *testing.T) {
			seq, views, snaps := capture()
			cp := e.checkpoint()
			items := []Spec{logicTestTask("x"), logicTestTaskIf("y", logicTestStrptr("false"), "x")}
			tr, err := e.Apply(Event{Type: EventAdd, Parent: "R", Items: items, Ref: "add-1"})
			if err != nil {
				t.Fatal(err)
			}
			if len(tr.Logic.Created) != 2 || tr.Logic.Created[0].Node != "R.2" || tr.Logic.Created[1].Node != "R.3" {
				t.Fatalf("created %+v", tr.Logic.Created)
			}
			cp.restore(e) // the storage commit failed at this cut
			gotSeq, gotViews, gotSnaps := capture()
			if gotSeq != seq || !reflect.DeepEqual(gotViews, views) || !reflect.DeepEqual(gotSnaps, snaps) {
				t.Fatalf("failed Add leaked public state: seq %d→%d", seq, gotSeq)
			}
			cp = e.checkpoint() // base again, taken before the retry's Apply
			retry, err := e.Apply(Event{Type: EventAdd, Parent: "R", Items: items, Ref: "add-1"})
			if err != nil {
				t.Fatal(err)
			}
			if retry.Sequence != tr.Sequence || len(retry.Logic.Created) != len(tr.Logic.Created) {
				t.Fatalf("retry diverged: seq %d/%d", retry.Sequence, tr.Sequence)
			}
			for i := range tr.Logic.Created {
				if retry.Logic.Created[i] != tr.Logic.Created[i] {
					t.Fatalf("retry IDs %+v, want %+v", retry.Logic.Created, tr.Logic.Created)
				}
			}
			cp.restore(e) // the retry's commit fails too; engine back to base again
			gotSeq, gotViews, gotSnaps = capture()
			if gotSeq != seq || !reflect.DeepEqual(gotViews, views) || !reflect.DeepEqual(gotSnaps, snaps) {
				t.Fatal("retry rollback diverged")
			}
		})
	}
}

// P1 Add rollback (runtime seam): a commit-hook failure on an Add — injected
// at the four storage phases — faults the Runner, but the Engine is restored
// from its checkpoint before the fault answers are published, so the failed
// Add leaves no quarantined engine state behind.
func TestRuntimeCommitAddFaultRestoresEngine(t *testing.T) {
	for _, cut := range []string{"before_first_write", "mid_commit", "at_commit", "read_back"} {
		t.Run(cut, func(t *testing.T) {
			r, ex, _, ctx := runtimeTestCommitNew(t, func(ctx context.Context, tr Transition) error {
				if tr.Event.Type != EventAdd {
					return nil
				}
				switch cut {
				case "mid_commit":
					MarkCommitPhase(ctx, CommitPhaseStatements)
				case "at_commit", "read_back":
					MarkCommitPhase(ctx, CommitPhaseCommit)
				}
				return ErrCommitFailed
			})
			runtimeTestSubmit(t, ctx, r, "r", runtimeTestBatch(ModeParallel, NotifyAll, runtimeTestTask()))
			a := runtimeTestAccept(t, ctx, r, ex, &runtimeTestExecution{})
			eng := r.engine
			views := map[ID]NodeView{}
			r.mu.Lock()
			for id, n := range eng.nodes {
				views[id] = n.view
			}
			seq, count := eng.sequence, len(eng.nodes)
			r.mu.Unlock()
			_, err := r.Add(ctx, AddRequest{Parent: "r", Items: []Spec{runtimeTestTask()}})
			if !errors.Is(err, ErrCommitFailed) {
				t.Fatalf("add err %v", err)
			}
			runtimeTestReceive(t, ctx, r.Faulted())
			// The fault is published by the commit worker; the owner loop then
			// restores the Engine under r.mu, so wait for that restore.
			require.Eventually(t, func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return eng.sequence == seq && len(eng.nodes) == count
			}, 5*time.Second, 5*time.Millisecond, "failed Add left the Engine advanced")
			r.mu.Lock()
			defer r.mu.Unlock()
			if eng.sequence != seq || len(eng.nodes) != count {
				t.Fatalf("failed Add leaked engine state: seq %d→%d nodes %d→%d", seq, eng.sequence, count, len(eng.nodes))
			}
			for id, v := range views {
				n := eng.nodes[id]
				if n == nil || n.view != v {
					t.Fatalf("view %s diverged: %+v vs %+v", id, n.view, v)
				}
			}
			_ = a
		})
	}
}

// Rollback→retry→settle: the checkpoint's logic reverse index must address
// the CLONED tree, never the speculative originals. After a failed Add is
// rolled back, a still-pending consumer is woken by its producer's baseline
// terminal fact and evaluates `needs.x.result == 'completed'` against the
// restored (correct) sibling state — with un-remapped logicMembers/
// logicNames the wake identity misses and the consumer is never evaluated.
func TestEngineAddRollbackRetainsBaselineLogicFacts(t *testing.T) {
	e := coreTestEngine(t, 8)
	obs := map[ID]int{}
	e.decisions = &decisionInstrument{observe: func(id ID, _ logic.Outcome, _ string) { obs[id]++ }}
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, logicTestTask("g")))
	src := logicTestStrptr("needs.x.result == 'completed'")
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Ref: "a1", Items: []Spec{
		logicTestTask("x"), logicTestTaskIf("y", src, "x"),
	}})
	cp := e.checkpoint()
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Ref: "a2", Items: []Spec{coreTestTask("")}})
	cp.restore(e) // the second Add's storage commit failed; undo it entirely
	if _, ok := e.View("R.4"); ok {
		t.Fatal("rolled-back Add left its node installed")
	}
	coreTestFinish(t, e, "R.2", StateCompleted) // x settles on the cloned tree
	if obs["R.3"] != 1 {
		t.Fatalf("consumer evaluations %d, want exactly 1", obs["R.3"])
	}
	if v, _ := e.View("R.3"); v.State != StateStarting || v.Attempts != 1 {
		t.Fatalf("predicate true did not admit the consumer: %+v", v)
	}
	coreTestFinish(t, e, "R.3", StateCompleted)
	fin := coreTestFinish(t, e, "R.1", StateCompleted) // last producer settles the root
	if v, _ := e.View("R"); v.State != StateCompleted || fin.SettledRoots[0].Counts.Completed != 3 {
		t.Fatalf("baseline settle diverged: %+v %+v", v, fin.SettledRoots)
	}
}

// P2 drainscan: compaction scans only the suffix from the lowest nilled slot. M dormant gated leaves (kept Pending by 8 never-settled (Starting) logic
// producers, 8 roots) plus one decided leaf per phase. Head: H is
// submitted FIRST so H.2 sits at pending[0]; finishing H.1 decides and
// dequeues it: compactPending += M+1 (nil + M dormants), pendingMoves += M.
// Tail: T is submitted LAST so T.2 is the last pending slot; finishing T.1
// truncates without scanning: compactPending += 0, pendingMoves += 0.
func TestEngineLogicDrainCompactScanBounded(t *testing.T) {
	for _, m := range []int{64, 1024} {
		t.Run(fmt.Sprintf("M=%d", m), func(t *testing.T) {
			e, err := NewEngine(Limits{MaxConcurrent: 4096, MaxDepth: 8, MaxNodes: 4096})
			if err != nil {
				t.Fatal(err)
			}
			inst := &decisionInstrument{}
			e.decisions = inst
			coreTestSubmit(t, e, "H", coreTestBatch(ModeParallel, 0, logicTestTask("ph"), logicTestTask("hl", "ph")))
			per := m / 8
			for r := 1; r <= 8; r++ {
				items := []Spec{logicTestTask("p")}
				for i := 1; i <= per; i++ {
					items = append(items, logicTestTask(fmt.Sprintf("d%d_%d", r, i), "p"))
				}
				coreTestSubmit(t, e, ID(fmt.Sprintf("D%d", r)), coreTestBatch(ModeParallel, 0, items...))
			}
			if len(e.pending) != m+1 || len(e.ready) != 0 {
				t.Fatalf("queue before drain: pending %d ready %d", len(e.pending), len(e.ready))
			}
			if v, _ := e.View(ID(fmt.Sprintf("D8.%d", per+1))); v.State != StatePending {
				t.Fatalf("dormant leaf not Pending: %+v", v)
			}
			scan0, mov0 := inst.compactPending, inst.pendingMoves
			coreTestFinish(t, e, "H.1", StateCompleted) // H.2 ready, decided, dequeued at pending[0]
			if got := inst.compactPending - scan0; got != m+1 {
				t.Fatalf("head removal scanned %d pending slots, want exactly %d (nil hole + %d dormants)", got, m+1, m)
			}
			if got := inst.pendingMoves - mov0; got != m {
				t.Fatalf("head removal moved %d pending entries, want exactly %d", got, m)
			}
			if v, _ := e.View("H.2"); v.State != StateStarting {
				t.Fatalf("head leaf not decided/admitted: %+v", v)
			}
			coreTestSubmit(t, e, "T", coreTestBatch(ModeParallel, 0, logicTestTask("tp"), logicTestTask("tl", "tp")))
			scan1, mov1 := inst.compactPending, inst.pendingMoves
			coreTestFinish(t, e, "T.1", StateCompleted) // T.2 decided at last pending slot: tail truncation
			if got := inst.compactPending - scan1; got != 0 {
				t.Fatalf("tail removal scanned %d pending slots, want 0", got)
			}
			if got := inst.pendingMoves - mov1; got != 0 {
				t.Fatalf("tail removal moved %d pending entries, want 0", got)
			}
			if v, _ := e.View("T.2"); v.State != StateStarting {
				t.Fatalf("tail leaf not decided/admitted: %+v", v)
			}
			if len(e.pending) != m || e.pendingDue != 0 || len(e.ready) != 0 {
				t.Fatalf("queue after drains: pending %d due %d ready %d", len(e.pending), e.pendingDue, len(e.ready))
			}
		})
	}
}
