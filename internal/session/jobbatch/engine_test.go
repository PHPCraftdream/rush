package jobbatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

func coreTestTask(group string) Spec { return Spec{Task: &TaskSpec{Kind: "controlled", Group: group}} }

func coreTestBatch(mode Mode, cap int, items ...Spec) Spec {
	return Spec{Batch: &BatchSpec{Mode: mode, Notify: NotifyEach, MaxParallel: cap, Items: items}}
}

func coreTestEngine(t *testing.T, cap int) *Engine {
	t.Helper()
	e, err := NewEngine(Limits{MaxConcurrent: cap, MaxDepth: 8, MaxNodes: 100})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func coreTestApply(t *testing.T, e *Engine, ev Event) Transition {
	t.Helper()
	tr, err := e.Apply(ev)
	if err != nil {
		t.Fatalf("event %+v: %v", ev, err)
	}
	coreTestInvariant(t, e, tr)
	return tr
}

func coreTestSubmit(t *testing.T, e *Engine, id ID, s Spec) Transition {
	t.Helper()
	return coreTestApply(t, e, Event{Type: EventSubmit, Root: id, Spec: s})
}

func coreTestFinish(t *testing.T, e *Engine, id ID, state State) Transition {
	t.Helper()
	n, _ := e.View(id)
	if !e.nodes[id].accepted {
		coreTestApply(t, e, Event{Type: EventStarted, Node: id, Token: n.Token})
	}
	return coreTestApply(t, e, Event{Type: EventSettled, Node: id, Token: n.Token, Result: Result{State: state}})
}

func coreTestReject(t *testing.T, e *Engine, ev Event, want error) {
	t.Helper()
	before := e.sequence
	views := map[ID]NodeView{}
	for id, n := range e.nodes {
		views[id] = n.view
	}
	tr, err := e.Apply(ev)
	if !errors.Is(err, want) || !reflect.DeepEqual(tr, Transition{}) || e.sequence != before {
		t.Fatalf("reject %+v: %+v %v", ev, tr, err)
	}
	for id, v := range views {
		if e.nodes[id].view != v {
			t.Fatal("rejection mutated", id)
		}
	}
}

func coreTestInvariant(t *testing.T, e *Engine, tr Transition) {
	t.Helper()
	active := 0
	groups := map[string]int{}
	for _, n := range e.nodes {
		if n.task != nil {
			// Ledgers count CHARGED leaves: an uncharged parked leaf (post-Y W/A) stays State.Active but matches no ledger entry; logical Counts.Active is unchanged - only the ledger oracle aligns with charged-unit accounting.
			if n.view.State.Active() && (n.park == nil || n.park.Charged) {
				active++
				groups[n.task.Group]++
			}
			continue
		}
		live := false
		for _, c := range n.children {
			live = live || !c.view.State.Terminal()
		}
		if live == n.view.State.Terminal() {
			t.Fatalf("batch invariant %s %+v", n.view.ID, n.view)
		}
		if n.view.State.Terminal() {
			var check func(*treeNode)
			check = func(p *treeNode) {
				for _, c := range p.children {
					if !c.view.State.Terminal() {
						t.Fatalf("terminal batch %s has live descendant %s", n.view.ID, c.view.ID)
					}
					check(c)
				}
			}
			check(n)
		}
		if n.view.MaxParallel > 0 && e.subtreeActive(n) > n.view.MaxParallel {
			t.Fatal("subtree cap")
		}
	}
	if active != e.active || active > e.limits.MaxConcurrent {
		t.Fatal("global accounting")
	}
	for g := range e.groups {
		if e.groups[g] != groups[g] {
			t.Fatalf("group accounting %q: got %d want %d", g, e.groups[g], groups[g])
		}
	}
	for g, cap := range e.limits.ByGroup {
		if groups[g] > cap {
			t.Fatal("group cap", g)
		}
	}
	for g, a := range groups {
		if e.groups[g] != a {
			t.Fatal("group accounting")
		}
		if cap, ok := e.limits.ByGroup[g]; ok && a > cap {
			t.Fatal("group cap")
		}
	}
	for _, c := range tr.Commands {
		if c.Type == CommandStartLeaf {
			for n := e.nodes[c.Node]; n != nil; n = n.parent {
				if n.view.State.Terminal() || n.view.Cause != CauseNone {
					t.Fatal("start beneath terminal/cause", c)
				}
			}
		}
	}
	for _, notice := range tr.Notices {
		n := e.nodes[notice.Node]
		if !n.view.State.Terminal() {
			t.Fatal("nonterminal notice")
		}
		for _, other := range tr.Notices {
			if n.parent != nil && len(n.parent.children) == 1 && other.Node == n.parent.view.ID {
				t.Fatal("sole child notice")
			}
		}
	}
}

func TestCoreE1TaskRootRejected(t *testing.T) {
	e := coreTestEngine(t, 1)
	coreTestReject(t, e, Event{Type: EventSubmit, Root: "R", Spec: coreTestTask("")}, ErrInvalidSpec)
}

func TestCoreE2SequentialNestedBudgets(t *testing.T) {
	for _, cap := range []int{0, 1} {
		t.Run(string(rune('0'+cap)), func(t *testing.T) {
			e := coreTestEngine(t, 3)
			tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeSequential, cap, coreTestBatch(ModeParallel, 0, coreTestTask("g"), coreTestTask("h")), coreTestTask("h")))
			want := 2
			if cap == 1 {
				want = 1
			}
			if len(tr.Commands) != want {
				t.Fatalf("commands %v", tr.Commands)
			}
			coreTestFinish(t, e, "R.1.1", StateCompleted)
			coreTestFinish(t, e, "R.1.2", StateCompleted)
			v, _ := e.View("R.2")
			if v.State != StateStarting {
				t.Fatal(v)
			}
		})
	}
	e, err := NewEngine(Limits{MaxConcurrent: 4, ByGroup: map[string]int{"g": 1, "h": 2}, MaxDepth: 8, MaxNodes: 100})
	if err != nil {
		t.Fatal(err)
	}
	tr := coreTestSubmit(t, e, "M", coreTestBatch(ModeParallel, 0, coreTestTask("g"), coreTestTask("g"), coreTestTask("h"), coreTestTask("h")))
	if len(tr.Commands) != 3 {
		t.Fatal(tr.Commands)
	}
	coreTestApply(t, e, Event{Type: EventStopRequested, Node: "M.1"})
	if e.active != 3 {
		t.Fatal("stop freed unit")
	}
}

func TestCoreE3FailureSkippingPreservesTerminal(t *testing.T) {
	for _, state := range []State{StateFailed, StateTimedOut, StateInterrupted, StateCancelled} {
		e := coreTestEngine(t, 2)
		coreTestSubmit(t, e, "R", coreTestBatch(ModeSequential, 0, coreTestTask(""), coreTestBatch(ModeParallel, 0, coreTestTask("")), coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestBatch(ModeParallel, 0))))
		coreTestApply(t, e, Event{Type: EventStopRequested, Node: "R.2"})
		coreTestFinish(t, e, "R.1", state)
		v, _ := e.View("R.2")
		if v.State != StateCancelled {
			t.Fatal(v)
		}
		v, _ = e.View("R.3")
		if state == StateCancelled {
			if v.State != StateRunning {
				t.Fatal(v)
			}
		} else if v.State != StateSkipped {
			t.Fatal(v)
		}
		empty, _ := e.View("R.3.2")
		if empty.State != StateCompleted {
			t.Fatal(empty)
		}
	}
	e := coreTestEngine(t, 1)
	s := coreTestBatch(ModeSequential, 0, coreTestTask(""), coreTestTask(""))
	s.Batch.OnFail = OnFailContinue
	coreTestSubmit(t, e, "C", s)
	tr := coreTestFinish(t, e, "C.1", StateFailed)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.2" {
		t.Fatal(tr)
	}
}

func TestCoreE4PersistentRoundRobin(t *testing.T) {
	e := coreTestEngine(t, 1)
	coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask(""), coreTestTask("")))
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask("")))
	tr := coreTestFinish(t, e, "A.1", StateCompleted)
	if tr.Commands[0].Node != "B.1" {
		t.Fatal(tr.Commands)
	}
	tr = coreTestFinish(t, e, "B.1", StateCompleted)
	if tr.Commands[0].Node != "A.2" {
		t.Fatal(tr.Commands)
	}
	tr = coreTestFinish(t, e, "A.2", StateCompleted)
	if tr.Commands[0].Node != "B.2" {
		t.Fatal(tr.Commands)
	}
}

func TestCoreE5CapacityGenerationBothOrdersStaleToken(t *testing.T) {
	for _, signalFirst := range []bool{false, true} {
		e := coreTestEngine(t, 1)
		tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("g")))
		old := tr.Commands[0].Token
		if signalFirst {
			coreTestApply(t, e, Event{Type: EventCapacityAvailable, Group: "g"})
		}
		tr = coreTestApply(t, e, Event{Type: EventStartRejected, Node: "R.1", Token: old, Reason: RejectCapacity})
		if !signalFirst {
			if len(tr.Commands) != 0 {
				t.Fatal("spin")
			}
			tr = coreTestApply(t, e, Event{Type: EventCapacityAvailable, Group: "g"})
		}
		if len(tr.Commands) != 1 || tr.Commands[0].Token <= old {
			t.Fatal(tr)
		}
		coreTestReject(t, e, Event{Type: EventStartRejected, Node: "R.1", Token: old, Reason: RejectCapacity}, ErrInvalidEvent)
		coreTestReject(t, e, Event{Type: EventDeadlineExpired, Node: "R.1", Token: old}, ErrInvalidEvent)
		coreTestFinish(t, e, "R.1", StateCompleted)
	}
}

func TestCoreE5SettledGenerationUnblocks(t *testing.T) {
	e := coreTestEngine(t, 2)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("g"), coreTestTask("g")))
	n, _ := e.View("R.2")
	coreTestApply(t, e, Event{Type: EventStartRejected, Node: n.ID, Token: n.Token, Reason: RejectCapacity})
	tr := coreTestFinish(t, e, "R.1", StateCompleted)
	if e.generation["g"] != 1 || len(tr.Commands) != 1 || tr.Commands[0].Node != "R.2" {
		t.Fatal(tr, e.generation)
	}
}

func TestCoreE6ControlRetryTable(t *testing.T) {
	for _, target := range []ID{"R", "R.1"} {
		for _, siblingAcked := range []bool{false, true} {
			for _, code := range []string{"", CodeStopFailed, CodeStopPanic, CodeStopTimeout} {
				t.Run(string(target)+"/"+fmt.Sprint(siblingAcked)+"/"+code, func(t *testing.T) {
					e := coreTestEngine(t, 3)
					coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestBatch(ModeParallel, 0, coreTestTask("")), coreTestTask("")))
					coreTestFinish(t, e, "R.3", StateCompleted)
					tr := coreTestApply(t, e, Event{Type: EventStopRequested, Node: "R"})
					if len(tr.Commands) != 2 {
						t.Fatal(tr)
					}
					if siblingAcked {
						n, _ := e.View("R.2.1")
						coreTestApply(t, e, Event{Type: EventControlReported, Node: n.ID, Token: n.Token, Op: ControlOpStop})
					}
					for _, id := range []ID{target, "R.2", "R.2.1"} {
						tr = coreTestApply(t, e, Event{Type: EventStopRequested, Node: id})
						if len(tr.Commands) != 0 || len(tr.Changed) != 0 {
							t.Fatal("latched pending/acked retry changed nodes", id, tr)
						}
					}
					n, _ := e.View("R.1")
					coreTestApply(t, e, Event{Type: EventControlReported, Node: n.ID, Token: n.Token, Op: ControlOpStop, Code: code})
					coreTestReject(t, e, Event{Type: EventControlReported, Node: n.ID, Token: n.Token, Op: ControlOpStop}, ErrInvalidEvent)
					tr = coreTestApply(t, e, Event{Type: EventStopRequested, Node: target})
					want := 1
					if code == "" {
						want = 0
					}
					if len(tr.Commands) != want || len(tr.Changed) != want {
						t.Fatal(tr)
					}
					if code != "" {
						v, _ := e.View(n.ID)
						if tr.Changed[0] != v || !reflect.DeepEqual(tr.Commands[0], Command{Type: CommandStopLeaf, Node: n.ID, Token: n.Token, Cause: CauseStop}) || v.ControlError != code || !v.ControlPending {
							t.Fatal(v)
						}
					}
					tr = coreTestApply(t, e, Event{Type: EventStopRequested, Node: "R"})
					if len(tr.Commands) != 0 || len(tr.Changed) != 0 {
						t.Fatal("fully latched nested subtree changed", tr)
					}
					coreTestFinish(t, e, "R.1", StateCompleted)
					tr = coreTestFinish(t, e, "R.2.1", StateCompleted)
					if tr.SettledRoots[0].State != StateCancelled || tr.SettledRoots[0].Counts.Completed != 1 {
						t.Fatal(tr)
					}
				})
			}
		}
	}
}

func TestCoreE6LastPendingStopSettlement(t *testing.T) {
	e := coreTestEngine(t, 1)
	coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestBatch(ModeParallel, 0, coreTestTask("")), coreTestTask("")))
	coreTestApply(t, e, Event{Type: EventStopRequested, Node: "B.1"})
	v, _ := e.View("B")
	if v.State != StatePending {
		t.Fatal(v)
	}
	tr := coreTestApply(t, e, Event{Type: EventStopRequested, Node: "B.2"})
	if len(tr.Commands) != 0 || len(tr.SettledRoots) != 1 || tr.SettledRoots[0].Root != "B" || tr.SettledRoots[0].Counts.Cancelled != 2 {
		t.Fatal(tr)
	}
	v, _ = e.View("B")
	if v.Cause != CauseNone || v.State != StateCancelled {
		t.Fatal(v)
	}
	coreTestReject(t, e, Event{Type: EventAdd, Parent: "B", Items: []Spec{coreTestTask("")}}, ErrTerminal)
}

func TestCoreE7AddAtomicBoundsIDsEmpty(t *testing.T) {
	e, err := NewEngine(Limits{MaxConcurrent: 1, MaxDepth: 3, MaxNodes: 5})
	if err != nil {
		t.Fatal(err)
	}
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestReject(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{coreTestTask(""), {}}}, ErrInvalidSpec)
	coreTestReject(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{coreTestBatch(ModeParallel, 0, coreTestBatch(ModeParallel, 0, coreTestTask("")))}}, ErrInvalidSpec)
	tr := coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{coreTestBatch(ModeParallel, 0), coreTestTask("")}})
	if tr.Changed[0].ID != "R.2" || tr.Changed[1].ID != "R.3" {
		t.Fatal(tr.Changed)
	}
	coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{coreTestTask("")}})
	coreTestReject(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{coreTestTask("")}}, ErrInvalidSpec)
	coreTestReject(t, e, Event{Type: EventSubmit, Root: "R", Spec: coreTestBatch(ModeParallel, 0)}, ErrDuplicateRoot)
	z := coreTestEngine(t, 1)
	tr = coreTestSubmit(t, z, "Z", coreTestBatch(ModeParallel, 0, coreTestBatch(ModeSequential, 0), coreTestBatch(ModeParallel, 0, coreTestBatch(ModeParallel, 0))))
	if len(tr.Commands) != 0 || len(tr.SettledRoots) != 1 || tr.SettledRoots[0].Counts != (Counts{}) {
		t.Fatal(tr)
	}
	coreTestReject(t, z, Event{Type: EventAdd, Parent: "Z", Items: []Spec{coreTestTask("")}}, ErrTerminal)
}

func TestCoreFinalPendingDrainAndClosed(t *testing.T) {
	for _, mode := range []string{"none", "terminal", "pending", "starting", "running"} {
		t.Run(mode, func(t *testing.T) {
			e := coreTestEngine(t, 1)
			if mode == "terminal" {
				coreTestSubmit(t, e, "Z", coreTestBatch(ModeParallel, 0))
			}
			if mode == "pending" {
				tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("")))
				coreTestApply(t, e, Event{Type: EventStartRejected, Node: "R.1", Token: tr.Commands[0].Token, Reason: RejectCapacity})
			}
			if mode == "starting" || mode == "running" {
				tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("")))
				if mode == "running" {
					coreTestApply(t, e, Event{Type: EventStarted, Node: "R.1", Token: tr.Commands[0].Token})
				}
			}
			tr := coreTestApply(t, e, Event{Type: EventHostClosing})
			if mode == "starting" || mode == "running" {
				if tr.Final {
					t.Fatal("early final")
				}
				n, _ := e.View("R.1")
				coreTestReject(t, e, Event{Type: EventSubmit, Root: "X", Spec: coreTestBatch(ModeParallel, 0)}, ErrClosing)
				if mode == "starting" {
					tr = coreTestApply(t, e, Event{Type: EventStartRejected, Node: n.ID, Token: n.Token, Reason: RejectCancelled, Code: CodeStartFailed})
				} else {
					tr = coreTestFinish(t, e, n.ID, StateCompleted)
				}
			}
			if !tr.Final {
				t.Fatal("missing final")
			}
			for _, kind := range []EventType{EventSubmit, EventAdd, EventStopRequested, EventStarted, EventStartRejected, EventSettled, EventControlReported, EventCapacityAvailable, EventDeadlineExpired, EventHostClosing, EventRelease} {
				coreTestReject(t, e, Event{Type: kind}, ErrClosed)
			}
		})
	}
}

// Legacy batch fixture trace support (G2 LegacyScheduleTrace). Fixtures under
// testdata/legacy_batch hold literal event scripts and generated expected
// traces. Normal runs only compare. When RUSH_UPDATE_GOLDENS=1 (never set by
// any test), runLegacyTrace instead regenerates the corresponding fixture:
// json.MarshalIndent (struct declaration order; map keys would be sorted
// lexically), stable two-space indentation, trailing newline. The event
// script (steps[].event and steps[].rejects) is read from the fixture and
// written back verbatim, so an update replaces only the generated expected
// values under steps[].want.
//
// Schema: every step is exactly one accepted Event (one golden assertion set
// per event, never "assert only the last of N events"); Rejects are an
// ordered list applied immediately after that event, so a rejected operation
// is observed against the post-event state without confusing it with a later
// event. Want.Changed and Want.Views are ordered slices of {id, view} pairs,
// never maps; Changed carries the exact ordered views, not just changed IDs.
// A regenerated Want.Views covers every node that exists after the step,
// sorted lexically by ID.

type legacyTraceView struct {
	State          State        `json:"state"`
	Cause          Cause        `json:"cause,omitempty"`
	Ordinal        int          `json:"ordinal,omitempty"`
	Token          uint64       `json:"token,omitempty"`
	Attempts       int          `json:"attempts,omitempty"`
	Control        ControlState `json:"control,omitempty"`
	ControlPending bool         `json:"control_pending,omitempty"`
	Outcome        State        `json:"outcome,omitempty"`
}

type legacyTraceReject struct {
	Event Event  `json:"event"`
	Error string `json:"error"`
}

type legacyTraceViewWant struct {
	ID   ID              `json:"id"`
	View legacyTraceView `json:"view"`
}

type legacyTraceWant struct {
	Sequence     uint64                `json:"sequence"`
	Changed      legacyTraceChanged    `json:"changed,omitempty"`
	Commands     []Command             `json:"commands,omitempty"`
	Notices      []Notice              `json:"notices,omitempty"`
	SettledRoots []Summary             `json:"settled_roots,omitempty"`
	Final        bool                  `json:"final,omitempty"`
	Views        []legacyTraceViewWant `json:"views,omitempty"`
}

// legacyTraceChanged decodes Want.Changed in either the legacy fixture form
// of ordered ID strings or the exact ordered {id, view} form. Legacy entries
// remain readable so operator update mode can regenerate existing fixtures;
// compare mode always requires exact views.
type legacyTraceChanged []legacyTraceViewWant

func (c *legacyTraceChanged) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(legacyTraceChanged, 0, len(raw))
	for _, r := range raw {
		var w legacyTraceViewWant
		if err := json.Unmarshal(r, &w); err == nil && w.ID != "" {
			out = append(out, w)
			continue
		}
		var id ID
		if err := json.Unmarshal(r, &id); err != nil {
			return fmt.Errorf("changed entry: %v", err)
		}
		out = append(out, legacyTraceViewWant{ID: id})
	}
	*c = out
	return nil
}

type legacyTraceStep struct {
	Event   Event               `json:"event"`
	Rejects []legacyTraceReject `json:"rejects,omitempty"`
	Want    legacyTraceWant     `json:"want"`
}

func legacyTraceError(name string) error {
	switch name {
	case "invalid_spec":
		return ErrInvalidSpec
	case "invalid_event":
		return ErrInvalidEvent
	case "duplicate_root":
		return ErrDuplicateRoot
	case "unknown_node":
		return ErrUnknownNode
	case "terminal":
		return ErrTerminal
	case "not_terminal":
		return ErrNotTerminal
	case "unsupported":
		return ErrUnsupported
	case "released":
		return ErrReleased
	case "closing":
		return ErrClosing
	case "closed":
		return ErrClosed
	}
	return nil
}

func legacyTraceViewOf(v NodeView) legacyTraceView {
	return legacyTraceView{State: v.State, Cause: v.Cause, Ordinal: v.Ordinal, Token: v.Token, Attempts: v.Attempts, Control: v.Control, ControlPending: v.ControlPending, Outcome: v.Outcome.State}
}

// legacyTraceUpdateGoldens reports whether golden fixtures should be
// regenerated instead of compared. The environment is never set by any test;
// it is an operator-only switch.
func legacyTraceUpdateGoldens() bool { return os.Getenv("RUSH_UPDATE_GOLDENS") == "1" }

func legacyTraceWantOf(t *testing.T, name string, i int, e *Engine, tr Transition) legacyTraceWant {
	t.Helper()
	w := legacyTraceWant{Sequence: tr.Sequence, Final: tr.Final}
	for _, v := range tr.Changed {
		w.Changed = append(w.Changed, legacyTraceViewWant{ID: v.ID, View: legacyTraceViewOf(v)})
	}
	w.Commands, w.Notices, w.SettledRoots = tr.Commands, tr.Notices, tr.SettledRoots
	ids := make([]string, 0, len(e.nodes))
	for id := range e.nodes {
		ids = append(ids, string(id))
	}
	sort.Strings(ids)
	for _, id := range ids {
		v, ok := e.View(ID(id))
		if !ok {
			t.Fatalf("%s step %d: view %s missing", name, i, id)
		}
		w.Views = append(w.Views, legacyTraceViewWant{ID: ID(id), View: legacyTraceViewOf(v)})
	}
	return w
}

func runLegacyTrace(t *testing.T, name string) {
	t.Helper()
	path := filepath.Join("testdata", "legacy_batch", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Limits Limits            `json:"limits"`
		Steps  []legacyTraceStep `json:"steps"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	e, err := NewEngine(fx.Limits)
	if err != nil {
		t.Fatal(err)
	}
	for i := range fx.Steps {
		step := &fx.Steps[i]
		tr := coreTestApply(t, e, step.Event)
		// Rejects are part of the event script: applied identically in both
		// modes and written back unchanged on update.
		for _, r := range step.Rejects {
			coreTestReject(t, e, r.Event, legacyTraceError(r.Error))
		}
		got := legacyTraceWantOf(t, name, i, e, tr)
		if legacyTraceUpdateGoldens() {
			step.Want = got
			continue
		}
		w := step.Want
		if tr.Sequence != w.Sequence {
			t.Fatalf("%s step %d: sequence %d want %d", name, i, tr.Sequence, w.Sequence)
		}
		if !reflect.DeepEqual([]legacyTraceViewWant(got.Changed), []legacyTraceViewWant(w.Changed)) {
			t.Fatalf("%s step %d: changed views %+v want %+v", name, i, got.Changed, w.Changed)
		}
		if !reflect.DeepEqual(got.Commands, w.Commands) {
			t.Fatalf("%s step %d: commands %+v want %+v", name, i, tr.Commands, w.Commands)
		}
		if !reflect.DeepEqual(tr.Notices, w.Notices) {
			t.Fatalf("%s step %d: notices %+v want %+v", name, i, tr.Notices, w.Notices)
		}
		if !reflect.DeepEqual(tr.SettledRoots, w.SettledRoots) {
			t.Fatalf("%s step %d: settled roots %+v want %+v", name, i, tr.SettledRoots, w.SettledRoots)
		}
		if tr.Final != w.Final {
			t.Fatalf("%s step %d: final %v want %v", name, i, tr.Final, w.Final)
		}
		if !reflect.DeepEqual(got.Views, w.Views) {
			t.Fatalf("%s step %d: views %+v want %+v", name, i, got.Views, w.Views)
		}
	}
	if !legacyTraceUpdateGoldens() {
		return
	}
	out, err := json.MarshalIndent(fx, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(out, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyScheduleTraceOrderRotation(t *testing.T) {
	runLegacyTrace(t, "order.json")
}

func TestLegacyScheduleTraceCapacityGeneration(t *testing.T) {
	runLegacyTrace(t, "cap.json")
}

func TestLegacyScheduleTraceCauseStopDeadlineHostClose(t *testing.T) {
	runLegacyTrace(t, "cause.json")
}

func TestLegacyScheduleTraceSequentialContinueAndAppend(t *testing.T) {
	runLegacyTrace(t, "continue.json")
	runLegacyTrace(t, "append.json")
}

// G2/G3 literal characterization: empty structural children (RC-G2 "empty
// structural child") complete as pure decision events — they consume
// sequence and ordinals but emit no commands, while Add still emits notices
// for the two empty batch nodes carrying zero leaf counts. When the root
// later settles, its Done notice counts only the one actual leaf ("R.1"),
// not the empty batches; the G3 seq assertions above pin the sequence
// advance through both the Add and the settle.
func TestLegacyScheduleTraceEmptyChildDecision(t *testing.T) {
	e := coreTestEngine(t, 2)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	tr := coreTestApply(t, e, Event{Type: EventAdd, Parent: "R", Items: []Spec{
		coreTestBatch(ModeParallel, 0), coreTestBatch(ModeSequential, 0),
	}})
	want := []Notice{
		{Root: "R", Node: "R.2", Kind: KindBatch, State: StateCompleted, Counts: Counts{}},
		{Root: "R", Node: "R.3", Kind: KindBatch, State: StateCompleted, Counts: Counts{}},
	}
	if tr.Sequence != 2 || len(tr.Commands) != 0 || !reflect.DeepEqual(tr.Notices, want) {
		t.Fatalf("empty decision %+v want notices %+v", tr, want)
	}
	for id, ordinal := range map[ID]int{"R.2": 2, "R.3": 3} {
		v, ok := e.View(id)
		if !ok || v.State != StateCompleted || v.Ordinal != ordinal {
			t.Fatalf("empty child %s: %+v ok=%v", id, v, ok)
		}
	}
	tr = coreTestFinish(t, e, "R.1", StateCompleted)
	if tr.Sequence != 4 || len(tr.Commands) != 0 {
		t.Fatalf("settle %+v", tr)
	}
	wantSettled := []Notice{
		{Root: "R", Node: "R.1", Kind: KindTask, State: StateCompleted, Counts: Counts{Completed: 1}},
		{Root: "R", Node: "R", Kind: KindRoot, State: StateCompleted, Counts: Counts{Completed: 1}},
	}
	if !reflect.DeepEqual(tr.Notices, wantSettled) {
		t.Fatalf("notices %+v want %+v", tr.Notices, wantSettled)
	}
	if len(tr.SettledRoots) != 1 || tr.SettledRoots[0] != (Summary{Root: "R", State: StateCompleted, Counts: Counts{Completed: 1}, Sequence: 4}) {
		t.Fatalf("settled roots %+v", tr.SettledRoots)
	}
}

// G2 explicit batch caps: MaxParallel 0 admits everything at once, 1 admits
// strictly one at a time (the next start rides the settle transition), and a
// positive cap is observable on the batch view.
func TestLegacyScheduleTraceExplicitSubtreeCaps(t *testing.T) {
	e := coreTestEngine(t, 4)
	tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask("")))
	if len(tr.Commands) != 2 {
		t.Fatal(tr.Commands)
	}
	e = coreTestEngine(t, 4)
	tr = coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 1, coreTestTask(""), coreTestTask(""), coreTestTask("")))
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "R.1" {
		t.Fatal(tr.Commands)
	}
	if v, _ := e.View("R"); v.MaxParallel != 1 {
		t.Fatal(v)
	}
	coreTestFinish(t, e, "R.1", StateCompleted)
	tr = coreTestFinish(t, e, "R.2", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "R.3" {
		t.Fatal(tr.Commands)
	}
}

// Root rotation guard: settling a live root retires it and must advance the
// persistent round-robin so the surviving roots are still admitted in order.
func TestLegacyScheduleTraceRootRotationRetirementGuard(t *testing.T) {
	e := coreTestEngine(t, 2)
	coreTestSubmit(t, e, "A", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "C", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	// A and B occupy both slots (cap 2), so C is submitted queued: C.1 stays
	// pending. Settling A.1 retires root A, frees a slot, and the translated
	// round-robin cursor admits the queued C.1 — B.1 is already running.
	tr := coreTestFinish(t, e, "A.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "C.1" || tr.SettledRoots[0].Root != "A" {
		t.Fatal(tr)
	}
	// B settles with nothing left to admit: C.1 is already active.
	tr = coreTestFinish(t, e, "B.1", StateCompleted)
	if len(tr.Commands) != 0 || tr.SettledRoots[0].Root != "B" {
		t.Fatal(tr)
	}
	tr = coreTestFinish(t, e, "C.1", StateCompleted)
	if len(tr.Commands) != 0 || tr.SettledRoots[0].Root != "C" {
		t.Fatal(tr)
	}
}

// G2 nested parallel subtree: a parent MaxParallel cap must count active
// LEAVES in its subtree, not direct children. With cap 2, one nested parallel
// child holding two leaves plus a sibling leaf, counting direct children
// would admit all three leaves (only two direct children look busy-ish);
// leaf counting admits exactly the two nested leaves first and holds the
// sibling until one settles. Also pins the actual start IDs, tokens and
// order, and that caps 0/1/positive behavior stays covered by
// TestCoreE2SequentialNestedBudgets / TestLegacyScheduleTraceExplicitSubtreeCaps.
func TestLegacyScheduleTraceNestedCapCountsActiveLeaves(t *testing.T) {
	e := coreTestEngine(t, 4)
	tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 2,
		coreTestBatch(ModeParallel, 0, coreTestTask("a"), coreTestTask("a")),
		coreTestTask("a")))
	if len(tr.Commands) != 2 {
		t.Fatalf("starts %+v", tr.Commands)
	}
	if tr.Commands[0].Node != "R.1.1" || tr.Commands[1].Node != "R.1.2" {
		t.Fatalf("start order %+v", tr.Commands)
	}
	if tr.Commands[1].Token <= tr.Commands[0].Token {
		t.Fatalf("tokens %+v", tr.Commands)
	}
	if v, _ := e.View("R"); v.MaxParallel != 2 || v.State != StateRunning {
		t.Fatal(v)
	}
	if v, _ := e.View("R.2"); v.State != StatePending || v.Token != 0 {
		t.Fatal(v)
	}
	if e.subtreeActive(e.nodes["R"]) != 2 {
		t.Fatal("expected exactly two active leaves under the cap")
	}
	// Settling one nested leaf frees exactly one unit: the sibling leaf
	// R.2 starts, the remaining nested leaf stays untouched.
	tr = coreTestFinish(t, e, "R.1.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Node != "R.2" {
		t.Fatalf("admitted after settle: %+v", tr.Commands)
	}
	tr = coreTestFinish(t, e, "R.1.2", StateCompleted)
	if len(tr.Commands) != 0 {
		t.Fatalf("over-cap start: %+v", tr.Commands)
	}
	tr = coreTestFinish(t, e, "R.2", StateCompleted)
	if len(tr.SettledRoots) != 1 || tr.SettledRoots[0].Root != "R" || tr.SettledRoots[0].Counts.Completed != 3 {
		t.Fatal(tr)
	}
}

// Sequential batches admit max_parallel 0 or 1 and reject anything above 1;
// a negative max_parallel is invalid in every mode. on_fail supports stop
// (the default) and continue.
func TestCoreSequentialCapAndOnFailBounds(t *testing.T) {
	for _, cap := range []int{0, 1} {
		e := coreTestEngine(t, 4)
		coreTestSubmit(t, e, "R", coreTestBatch(ModeSequential, cap, coreTestTask(""), coreTestTask("")))
		if v, _ := e.View("R"); v.MaxParallel != cap {
			t.Fatalf("sequential max_parallel %d not kept: %+v", cap, v)
		}
	}
	e := coreTestEngine(t, 4)
	coreTestReject(t, e, Event{Type: EventSubmit, Root: "R", Spec: coreTestBatch(ModeSequential, 2, coreTestTask(""))}, ErrInvalidSpec)
	coreTestReject(t, e, Event{Type: EventSubmit, Root: "R", Spec: coreTestBatch(ModeParallel, -1, coreTestTask(""))}, ErrInvalidSpec)
	coreTestReject(t, e, Event{Type: EventSubmit, Root: "R", Spec: coreTestBatch(ModeSequential, -1, coreTestTask(""))}, ErrInvalidSpec)

	s := coreTestBatch(ModeSequential, 0, coreTestTask(""), coreTestTask(""))
	s.Batch.OnFail = OnFailContinue
	coreTestSubmit(t, e, "C", s)
	if v, _ := e.View("C"); v.OnFail != OnFailContinue {
		t.Fatalf("on_fail continue not kept: %+v", v)
	}
}

// A selected notice carries separate Root and Node fields: the root id and the
// node the notice reports.
func TestCoreNoticeRootAndNodeFields(t *testing.T) {
	e := coreTestEngine(t, 1)
	coreTestSubmit(t, e, "E", coreTestBatch(ModeParallel, 0, coreTestBatch(ModeParallel, 0, coreTestTask(""), coreTestTask("")), coreTestTask("")))
	tr := coreTestFinish(t, e, "E.1.1", StateCompleted)
	if len(tr.Notices) != 1 {
		t.Fatalf("notices %+v", tr.Notices)
	}
	if tr.Notices[0].Root != ID("E") || tr.Notices[0].Node != ID("E.1.1") {
		t.Fatalf("notice %+v, want Root E and Node E.1.1", tr.Notices[0])
	}
}

// A4 reverse-edge wake: an anonymous (unnamed) logic consumer is a member of
// the frozen sibling graph's logicMembers and must be woken through the
// reverse dependency index when its named producer settles. An
// implementation that resolves reverse consumers only via the logicNames
// name map misses anonymous leaves, so R.2 stays pending with no Start
// command in the producer's settle transition — the first failing
// assertion below.
func TestEngineAnonymousLogicConsumerWakesByOrdinal(t *testing.T) {
	e := coreTestEngine(t, 4)
	tr := coreTestSubmit(t, e, "R", coreTestBatch(ModeParallel, 0,
		logicTestTask("p"), logicTestTaskIf("", nil, "p")))
	starts := 0
	for _, c := range tr.Commands {
		if c.Type == CommandStartLeaf {
			starts++
			if c.Node != "R.1" {
				t.Fatalf("unexpected initial start %v", c)
			}
		}
	}
	if starts != 1 {
		t.Fatalf("initial commands %v, want exactly one start for R.1", tr.Commands)
	}
	if v, _ := e.View("R.2"); v.State != StatePending || v.Attempts != 0 {
		t.Fatalf("anonymous leaf before wake: %+v", v)
	}
	tr = coreTestFinish(t, e, "R.1", StateCompleted)
	if len(tr.Commands) != 1 || tr.Commands[0].Type != CommandStartLeaf || tr.Commands[0].Node != "R.2" {
		t.Fatalf("producer settle commands %v, want one start for R.2", tr.Commands)
	}
	if v, _ := e.View("R.2"); v.State != StateStarting || v.Attempts != 1 {
		t.Fatalf("anonymous leaf after wake: %+v", v)
	}
	coreTestFinish(t, e, "R.2", StateCompleted)
	if r, _ := e.View("R"); r.State != StateCompleted {
		t.Fatalf("root after consumer settles: %+v", r)
	}
}

// S4/S5 sequential: an all-skipped sequential group completes with zero
// starts while the single capacity slot is held elsewhere, and a decision
// error is an unstarted failed consumer with no dispatch.
func TestSequentialAllSkippedAtCapacityAndDecisionError(t *testing.T) {
	e := coreTestEngine(t, 1)
	coreTestSubmit(t, e, "B", coreTestBatch(ModeParallel, 0, coreTestTask("")))
	coreTestSubmit(t, e, "S", coreTestBatch(ModeSequential, 0,
		logicTestTaskIf("a", logicTestStrptr("false")),
		logicTestTask("c", "a")))
	if v, _ := e.View("S"); v.State != StateCompleted || v.Attempts != 0 {
		t.Fatal(v)
	}
	if v, _ := e.View("S.1"); v.State != StateSkipped || v.Attempts != 0 || v.Outcome.Code != reasonConditionFalse {
		t.Fatal(v)
	}
	if v, _ := e.View("S.2"); v.State != StateSkipped || v.Attempts != 0 || v.Outcome.Code != reasonNeedsNotSuccessful {
		t.Fatal(v)
	}
	e = coreTestEngine(t, 2)
	coreTestSubmit(t, e, "R", coreTestBatch(ModeSequential, 0,
		logicTestTask("a"), logicTestTaskIf("cd", logicTestStrptr("true"), "a")))
	e.decisions = &decisionInstrument{budget: 2}
	coreTestFinish(t, e, "R.1", StateCompleted)
	if v, _ := e.View("R.2"); v.State != StateFailed || v.Attempts != 0 || v.Outcome.Code != codeConditionError {
		t.Fatal(v)
	}
	if b, _ := e.View("R"); b.State != StateFailed {
		t.Fatal(b)
	}
}
