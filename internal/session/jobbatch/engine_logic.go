package jobbatch

import (
	"errors"
	"fmt"
	"sort"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
)

// engine_logic.go closes P1b logic decisions on the owner's ordered event
// stream: clone/validate the internal definitions into the pure component's
// frozen graph, gather immutable sibling status facts, evaluate each
// undecided leaf once in an open subtree, and convert decisions into
// terminal states before capacity admission. Legacy subtrees without
// definitions are never scanned or re-settled.

// decisionInstrument carries an optional test-only per-evaluation work
// budget override (positive budget routes decisions through
// Program.EvaluateWithBudget) and an optional observation hook. The engine
// field is nil in production, which means the default Program.Evaluate
// ceiling and no observation.
type decisionInstrument struct {
	budget  int // test-only: per-evaluation evaluator work budget override
	observe func(id ID, outcome logic.Outcome, reason string)
	// Test-only work counters, all zero in production (the instrument is
	// nil there). readyMoves/pendingMoves count ready/pending queue elements
	// shifted by an insertion, removal or compaction move (the linear-drain
	// proof); addScan counts staged children inspected by refreshAddLogic's
	// pre-scan; factAppends counts terminal facts appended by terminal().
	readyMoves, pendingMoves, addScan, factAppends int
}

// Decision outcomes the engine records on a leaf. Skipped leaves carry the
// Program's typed reason (needs_not_successful or condition_false);
// evaluation errors are terminal failed unstarted with a fixed non-sensitive
// code and no attempt, dispatch, token or stop command.
const (
	codeConditionError       = "condition_error"
	reasonNeedsNotSuccessful = "needs_not_successful"
	reasonConditionFalse     = "condition_false"
)

var errProgramNeedsMismatch = errors.New("jobbatch: compiled program needs do not match declared needs")

// LogicLeaf builds one logic-bearing task leaf from an accepted P1
// definition; it is the typed ingress boundary for decision specs (the
// internal logic field is never serialized). ifSrc empty means no explicit
// predicate — declared needs alone get the implicit success guard.
// Compile failures are returned as typed *logic.Diagnostic spec errors.
func LogicLeaf(name, ifSrc string, needs ...string) (Spec, error) {
	var src *string
	if ifSrc != "" {
		src = &ifSrc
	}
	p, err := logic.CompileGuard(src, "items."+name+".if", needs)
	if err != nil {
		return Spec{}, err
	}
	t := TaskSpec{Kind: "controlled", logic: &logicDefinition{Name: name, Needs: needs, Program: p}}
	return Spec{Task: &t}, nil
}

// logicGraph aliases the pure component's frozen sibling graph so the
// engine tree nodes need no direct logic-package import.
type logicGraph = logic.Graph

func cloneLogic(d *logicDefinition) *logicDefinition {
	if d == nil {
		return nil
	}
	c := *d
	if d.Needs != nil {
		c.Needs = append([]string(nil), d.Needs...)
	}
	return &c
}

// logicState converts an engine terminal State into its status fact.
func logicState(s State) logic.StatusValue { return logic.StatusValue(string(s)) }

// logicItemOf renders a leaf's definition for the pure sibling-graph binder.
// The Program is carried by the engine, not the wire shape; an explicit if
// source is preserved immutably from the compiled Program.
func logicItemOf(n *treeNode) logic.Item {
	it := logic.Item{Name: n.logic.Name, Needs: n.logic.Needs, Path: string(n.view.ID) + ".if"}
	if src, ok := n.logic.Program.Source(); ok {
		it.If = &src
	}
	return it
}

// logicDefinitionBytes is the engine's view of one sibling set's cumulative
// definition size (Name plus every Needs entry plus an explicit If source).
// It is not passed to logic.Bind: Bind already measures the exact versioned
// wire bytes of the submitted items itself, and bindSiblings always binds the
// full current set, so any pre-measured aggregate for the same defs would be
// counted twice and reject valid under-limit sets.
func logicDefinitionBytes(defs []*logicDefinition) int {
	total := 0
	for _, d := range defs {
		if d == nil {
			continue
		}
		total += len(d.Name)
		for _, need := range d.Needs {
			total += len(need)
		}
		if src, ok := d.Program.Source(); ok {
			total += len(src)
		}
	}
	return total
}

// refreshLogic validates and freezes the sibling graph for a batch node
// from its direct definitions plus staged additions. direct is the caller's
// aggregated "any direct definition" flag: the full Submit tree aggregates
// during build and sets logicSubtree before this call, so a legacy node
// (no logic subtree) is never scanned across its existing children - only
// staged direct definitions can exist there, so only they are bound; a
// staged nested subtree without direct definitions just promotes the flag.
// A node already carrying logic is fully re-scanned only when direct
// definitions exist. It never touches ancestor flags - publication-time
// propagation belongs to publishLogic - and mutates nothing beyond the
// node itself, and only on success. Errors are returned wrapped as spec
// errors.
func (e *Engine) refreshLogic(n *treeNode, extra []*treeNode, direct bool) (bool, error) {
	subtree := n.logic != nil || n.logicSubtree
	for _, c := range extra {
		direct, subtree = direct || c.logic != nil, subtree || c.logicSubtree
	}
	if !n.logicSubtree {
		if !direct {
			n.logicSubtree = subtree
			return false, nil
		}
		return e.bindSiblings(n, extra)
	}
	if !direct {
		return false, nil
	}
	for _, c := range n.children {
		direct = direct || c.logic != nil
	}
	if !direct {
		return false, nil
	}
	children := make([]*treeNode, 0, len(n.children)+len(extra))
	children = append(children, n.children...)
	children = append(children, extra...)
	return e.bindSiblings(n, children)
}

// errSequentialLogic is the typed unavailability error for decision
// definitions whose controlling feature (sequential position control) does
// not exist yet.
func errSequentialLogic(path string) error {
	return fmt.Errorf("%w: %w", ErrInvalidSpec, &logic.Diagnostic{Code: "not_yet_available", Feature: "sequential", Path: path})
}

// refreshAddLogic validates the logic impact of one Add before anything is
// installed or the sequence advances. direct and subtree are the caller's
// aggregation over the staged children from the existing staged-build loop,
// so a legacy parent with no staged logic impact returns with no staged
// scan, allocation or binder; only a possibly logic-bearing Add re-scans
// staged children for the sequential rejection path. Direct definitions on
// children of a sequential parent are rejected outright; a staged change
// with no logic impact on a legacy parent short-circuits before the binder,
// so legacy Adds never re-scan their staged children.
func (e *Engine) refreshAddLogic(n *treeNode, staged []*treeNode, direct, subtree bool) error {
	if !n.logicSubtree && !direct && !subtree {
		return nil
	}
	path := ""
	for _, c := range staged {
		if e.decisions != nil {
			e.decisions.addScan++
		}
		if c.logic != nil {
			direct = true
			if path == "" {
				path = string(c.view.ID) + ".if"
			}
		}
		subtree = subtree || c.logicSubtree
	}
	if direct && n.view.Mode == ModeSequential {
		return errSequentialLogic(path)
	}
	if !direct && !subtree && !n.logicSubtree {
		return nil
	}
	_, err := e.refreshLogic(n, staged, direct)
	return err
}

// bindSiblings binds children into a frozen sibling graph, compiles any
// missing implicit guards, verifies each carried Program covers exactly its
// declared needs, and installs the node's cache on success. Direct
// definitions on children of a sequential batch are a typed
// not_yet_available rejection: sequential position control is a later
// feature lane.
//
// Definition bytes are accounted per ROOT, nested parents included: the
// root's logicBytes holds the exact wire bytes of every installed sibling
// graph, and each (re)bind charges the root with the delta over this
// parent's previous graph, so cumulative Submit-plus-Add metadata can never
// exceed logic.MaxDefinitionBytes even across parallel child batches
// appended by later Adds. A failed bind charges nothing.
func (e *Engine) bindSiblings(n *treeNode, children []*treeNode) (bool, error) {
	if n.view.Mode == ModeSequential {
		for _, c := range children {
			if c.logic != nil {
				return false, errSequentialLogic(string(c.view.ID) + ".if")
			}
		}
	}
	items := make([]logic.Item, 0, len(children))
	members := make([]*treeNode, 0, len(children))
	names := make(map[string]*treeNode, len(children))
	for _, c := range children {
		if c.logic != nil {
			items = append(items, logicItemOf(c))
			members = append(members, c)
			if c.logic.Name != "" {
				names[c.logic.Name] = c
			}
		}
	}
	root := logicRoot(n)
	prev := 0
	if n.logicGraph != nil {
		prev = n.logicGraph.WireBytes
	}
	// Cumulative per-root budget: everything already bound under the root
	// (committed plus staged in this still-validating event) minus this
	// parent's previous graph (the complete set is re-bound below), so each
	// definition is charged exactly once against logic.MaxDefinitionBytes.
	graph, err := logic.Bind(items, root.logicBytes+e.defBytesPending-prev)
	if err == nil {
		for i := range members {
			def := members[i].logic
			if def.Program == nil && len(def.Needs) > 0 {
				def.Program, err = logic.CompileGuard(nil, items[i].Path, def.Needs)
			}
			if err != nil {
				break
			}
			if !def.Program.MatchesNeeds(def.Needs) {
				err = errProgramNeedsMismatch
				break
			}
			graph.Programs[i] = def.Program
		}
	}
	if err != nil {
		return true, fmt.Errorf("%w: %w", ErrInvalidSpec, err)
	}
	n.logicSubtree, n.logicGraph, n.logicNames, n.logicMembers = true, graph, names, members
	// Rollback-safe accounting: an already-installed root is only charged
	// after the whole validating event succeeds (defBytesPending, committed
	// by commitDefBytes and discarded by validate's reset on rejection); a
	// root still under construction is discarded with its node on failure.
	if e.nodes[root.view.ID] != nil {
		e.defBytesPending += graph.WireBytes - prev
	} else {
		root.logicBytes += graph.WireBytes - prev
	}
	return true, nil
}

// commitDefBytes installs the staged definition-byte total of one fully
// validated event onto its root.
func (e *Engine) commitDefBytes(root ID) {
	if r := e.nodes[root]; r != nil {
		r.logicBytes += e.defBytesPending
	}
	e.defBytesPending = 0
}

// publishLogic propagates the validated logic-subtree flag of an accepted
// Add parent to its ancestors and enqueues a newly logic-carrying root
// (once, in root-submission rank order) without rebuilding the validated
// graph or scanning e.live. A rejected Add never reaches this point and
// leaves every engine flag untouched.
func (e *Engine) publishLogic(n *treeNode) {
	if !n.logicSubtree {
		return
	}
	for p := n.parent; p != nil && !p.logicSubtree; p = p.parent {
		p.logicSubtree = true
	}
	root := n
	for root.parent != nil {
		root = root.parent
	}
	if !root.logicSubtree || root.view.State.Terminal() || root.logicQueued {
		return
	}
	root.logicQueued = true
	pos := len(e.logicLive)
	for i, r := range e.logicLive {
		if root.rootRank < r.rootRank {
			pos = i
			break
		}
	}
	e.logicLive = append(e.logicLive, nil)
	copy(e.logicLive[pos+1:], e.logicLive[pos:])
	e.logicLive[pos] = root
}

// settleDecideAdmit runs the ordinary settle pass over live roots, closes
// logic decisions to a fixed point, then admits; the single scheduling
// seam Apply uses.
func (e *Engine) settleDecideAdmit(t *coreTransition) {
	for _, root := range e.live {
		e.settle(root, t)
	}
	e.decide(t)
	e.admit(t)
}

// queueEntry is one leaf's slot in the persistent pending-decision queue.
// The queue survives across Apply events: entries are installed once when
// the leaf is accepted, ordered by (root submission rank, tree pre-order),
// and removed only when the leaf can never be decided again (decided,
// terminal, cause-latched, or its root is gone). The pending slice is the
// sorted lifecycle set; its due subset is mirrored into ready in the same
// order, and only ready entries are ever evaluated. A due entry owes
// exactly one evaluation; an entry evaluated without progress goes dormant
// until a wake targets it again.
type queueEntry struct {
	n    *treeNode
	rank int
	due  bool
}

// queueLeaf installs a newly accepted logic leaf into the pending queue,
// due once, at its (root rank, pre-order) position via binary-search
// insertion; the fast path appends when the leaf sorts past the tail.
func (e *Engine) queueLeaf(n *treeNode) {
	if n.logic == nil || n.q != nil {
		return
	}
	root := n
	for root.parent != nil {
		root = root.parent
	}
	ent := &queueEntry{n: n, rank: root.rootRank}
	n.q = ent
	last := len(e.pending) - 1
	if last < 0 || entryLess(e.pending[last], ent) {
		e.pending = append(e.pending, ent)
	} else {
		i := sort.Search(len(e.pending), func(i int) bool { return entryLess(ent, e.pending[i]) })
		e.pending = append(e.pending, nil)
		copy(e.pending[i+1:], e.pending[i:])
		e.pending[i] = ent
	}
	e.dueLeaf(n) // A newly accepted leaf owes one immediate evaluation.
}

// entryLess orders queue entries by root submission rank, then tree
// pre-order; nil compares ordered-before every live entry so the drain
// pass's nil-hole searches stay exact. No map iteration chooses order.
func entryLess(a, b *queueEntry) bool {
	if a == nil || b == nil {
		return a == nil && b != nil
	}
	if a.rank != b.rank {
		return a.rank < b.rank
	}
	return preLess(a.n, b.n)
}

// preLess reports whether node a precedes node b in tree pre-order, by
// climbing to the common ancestor and comparing child ordinals.
func preLess(a, b *treeNode) bool {
	if a == b {
		return false
	}
	x, y := a, b
	for x.depth > y.depth {
		x = x.parent
	}
	for y.depth > x.depth {
		y = y.parent
	}
	if x == y {
		return a.depth < b.depth // one is an ancestor of the other
	}
	for x.parent != y.parent {
		x, y = x.parent, y.parent
	}
	return x.view.Ordinal < y.view.Ordinal
}

// entryGone reports that a queue entry can never be decided again: the leaf
// is decided, terminal or cause-latched, or its root was removed by Release.
func (e *Engine) entryGone(n *treeNode) bool {
	if n.decided || n.view.State.Terminal() || n.view.Cause != CauseNone {
		return true
	}
	return e.nodes[n.view.Root] == nil
}

// removeReady removes exactly the given entry from the ready subset and
// clears its due flag with one binary search plus slice shift, decrementing
// pendingDue exactly once. Pending membership and n.q are preserved: a
// still-undecided leaf stays queued dormant until a later dueLeaf reinserts
// it once.
func (e *Engine) removeReady(ent *queueEntry) {
	if !ent.due {
		return
	}
	i := sort.Search(len(e.ready), func(i int) bool { return !entryLess(e.ready[i], ent) })
	if i >= len(e.ready) || e.ready[i] != ent {
		panic(fmt.Sprintf("engine: removeReady: exact entry for %s missing from ready queue (invariant violation)", ent.n.view.ID))
	}
	ent.due = false
	e.pendingDue--
	if e.draining {
		// Drain owns the pass: nil this exact slot (membership was just
		// verified) and let the pass compact once at its end.
		e.ready[i] = nil
		return
	}
	if e.decisions != nil {
		e.decisions.readyMoves += len(e.ready) - 1 - i
	}
	copy(e.ready[i:], e.ready[i+1:])
	j := len(e.ready) - 1
	e.ready[j] = nil
	e.ready = e.ready[:j]
}

// dequeue removes a leaf's entry from pending and, if still due, from ready
// with one binary search plus slice shift each: exact, with no scan over
// dormant entries. Called on decided/terminal/cause-latched leaves and on
// Release; when removeReady already cleared the due flag it touches only
// pending.
func (e *Engine) dequeue(n *treeNode) {
	ent := n.q
	if ent == nil {
		return
	}
	n.q = nil
	e.removeReady(ent)
	i := sort.Search(len(e.pending), func(i int) bool { return !entryLess(e.pending[i], ent) })
	if i >= len(e.pending) || e.pending[i] != ent {
		panic(fmt.Sprintf("engine: dequeue: exact entry for %s missing from pending queue (invariant violation)", ent.n.view.ID))
	}
	if e.draining {
		// Drain owns its removals: nil this exact slot and compact once at
		// the end of the pass.
		e.pending[i] = nil
		return
	}
	if e.decisions != nil {
		e.decisions.pendingMoves += len(e.pending) - 1 - i
	}
	copy(e.pending[i:], e.pending[i+1:])
	j := len(e.pending) - 1
	e.pending[j] = nil
	e.pending = e.pending[:j]
}

// compactQueue drops the drain pass's nil holes from the ready subset
// (ready) or pending queue in place, preserving order, counting each real
// element move against the queue's move counter, and truncates once.
func (e *Engine) compactQueue(ready bool) {
	q := &e.ready
	if !ready {
		q = &e.pending
	}
	s := *q
	j := 0
	for i := range s {
		if s[i] == nil {
			continue
		}
		if i != j {
			if e.decisions != nil {
				if ready {
					e.decisions.readyMoves++
				} else {
					e.decisions.pendingMoves++
				}
			}
			s[j] = s[i]
		}
		j++
	}
	for k := j; k < len(s); k++ {
		s[k] = nil
	}
	*q = s[:j]
}

// decide closes decisions through the persistent pending-decision queue's
// ready subset. The first pass evaluates exactly the due entries: leaves
// newly installed by this event's Submit/Add, plus anything woken by the
// event's own terminal facts (a no-logic Apply finds an empty ready set and
// touches nothing). Every later pass is a deterministic wake closure: the
// direct reverse-dependency consumers of each terminal fact of this event,
// plus the undecided leaves of the subtree opening at the next position
// under each sequential ancestor, in fact order. Decisions are monotone, so
// each pass that wakes decides at least one previously undecided leaf and
// the loop terminates. Dormant pending entries are never visited; terminal
// and release paths dequeue their entries exactly instead of deferring a
// prune pass.
func (e *Engine) decide(t *coreTransition) {
	if len(e.pending) == 0 {
		return
	}
	woken := 0
	for {
		if woken < len(t.facts) {
			e.wake(t.facts[woken:])
			woken = len(t.facts)
		}
		if len(e.ready) == 0 {
			return
		}
		e.drain(t)
	}
}

// drain runs one pass over the ready subset in order: it evaluates each due
// leaf exactly once, dequeues decided/terminal/cause-latched entries, and
// settles the affected roots so synthetic skip/error terminals cascade
// upward before the next wake pass and before admission. Entries dequeued
// mid-pass (by settle's terminals) are skipped via their nilled back-link;
// each decided leaf is already in t.facts via terminal, feeding the next
// pass's wake.
func (e *Engine) drain(t *coreTransition) {
	// One batch pass: removals nil their slots (exact membership search and
	// its panic stay active, in both queues) and the pass compacts once at
	// the end; each batch entry is consumed exactly once, order unchanged.
	e.draining = true
	roots := []*treeNode{}
	for i := 0; i < len(e.ready); i++ {
		ent := e.ready[i]
		if ent == nil {
			continue // removed earlier in this pass
		}
		n := ent.n
		if n.q != ent {
			// Dequeued by a settle triggered earlier in this pass.
			continue
		}
		if e.entryGone(n) {
			e.dequeue(n)
			continue
		}
		// Remove exactly this entry before evaluating; if the leaf stays
		// undecided it remains pending dormant and a later dueLeaf
		// reinserts it exactly once.
		e.removeReady(ent)
		if e.decideLeaf(n, t) {
			r := n
			for r.parent != nil {
				r = r.parent
			}
			known := false
			for _, x := range roots {
				known = known || x == r
			}
			if !known {
				roots = append(roots, r)
			}
		}
		if e.entryGone(n) {
			// A decided leaf (true latch or nil-program fast path) can
			// never be evaluated again: dequeue it in the same pass.
			e.dequeue(n)
		}
	}
	e.draining = false
	e.compactQueue(true)
	e.compactQueue(false)
	for _, root := range roots {
		e.settle(root, t)
	}
}

// wake marks the deterministic wake set of terminal facts due again, in
// fact order (no map iteration chooses order): for each fact, its direct
// consumers through the frozen sibling graph's reverse dependency index,
// plus the undecided logic leaves of the subtree opening at the next live
// position under each sequential ancestor.
func (e *Engine) wake(facts []*treeNode) {
	var mark func(*treeNode)
	mark = func(n *treeNode) {
		if n.task != nil {
			e.dueLeaf(n)
			return
		}
		if !n.logicSubtree {
			return
		}
		for _, c := range n.children {
			mark(c)
		}
	}
	for _, f := range facts {
		root := e.nodes[f.view.Root]
		if root == nil || !root.logicSubtree {
			continue // released root, or a legacy root with no logic to wake
		}
		p := f.parent
		if p == nil {
			continue
		}
		if g := p.logicGraph; g != nil && f.logic != nil {
			index := 0
			for _, m := range p.logicMembers {
				if m == f {
					break
				}
				index++
			}
			if index < len(p.logicMembers) {
				for _, i := range g.DependentsOf(index) {
					e.dueLeaf(p.logicMembers[i])
				}
			}
		}
		for a := f; a.parent != nil; a = a.parent {
			pa := a.parent
			if pa.view.Mode != ModeSequential {
				continue
			}
			for i, c := range pa.children {
				if c != a {
					continue
				}
				for _, s := range pa.children[i+1:] {
					if !s.view.State.Terminal() {
						mark(s)
						break // only the next opening position
					}
				}
				break
			}
		}
	}
}

// dueLeaf marks one undecided, cause-free pending leaf due for exactly one
// evaluation by inserting its entry into the ordered ready subset exactly
// once; already-due or gone leaves are untouched.
func (e *Engine) dueLeaf(n *treeNode) {
	if n == nil || n.q == nil || n.q.due || n.decided || n.view.State != StatePending || n.view.Cause != CauseNone {
		return
	}
	ent := n.q
	ent.due = true
	e.pendingDue++
	last := len(e.ready) - 1
	if last < 0 || entryLess(e.ready[last], ent) {
		e.ready = append(e.ready, ent)
		return
	}
	i := sort.Search(len(e.ready), func(i int) bool { return entryLess(ent, e.ready[i]) })
	if e.decisions != nil {
		e.decisions.readyMoves += len(e.ready) - i
	}
	e.ready = append(e.ready, nil)
	copy(e.ready[i+1:], e.ready[i:])
	e.ready[i] = ent
}

// decisionOpen reports whether the leaf sits in an open subtree: no
// released, terminal or cause-latched ancestor and, under sequential
// ancestors, no earlier nonterminal sibling chain before it. Capacity gates
// are deliberately absent: decisions close before admission.
func (e *Engine) decisionOpen(n *treeNode) bool {
	if e.closing {
		return false
	}
	child := n
	for p := n.parent; p != nil; p = p.parent {
		if p.released || p.view.State.Terminal() || p.view.Cause != CauseNone {
			return false
		}
		if p.view.Mode == ModeSequential {
			for _, c := range p.children {
				if !c.view.State.Terminal() {
					if c != child {
						return false
					}
					break
				}
			}
		}
		child = p
	}
	return true
}

// trackLogicRoot registers a newly submitted root that carries logic; roots
// submit in rising rank order, so appending preserves queue order. Legacy
// roots are never queued; a later nested Add promotes them via publishLogic.
func (e *Engine) trackLogicRoot(n *treeNode) {
	if !n.logicSubtree {
		return
	}
	n.logicQueued = true
	e.logicLive = append(e.logicLive, n)
}

// logicRoot climbs to the tree root of n (never nil for installed nodes).
func logicRoot(n *treeNode) *treeNode {
	r := n
	for r.parent != nil {
		r = r.parent
	}
	return r
}

// logicRecordOf builds the detached durable definition record of one logic
// leaf from the engine's own cloned state; Needs is copied, so later caller
// mutation of the returned Transition can never alias engine memory or
// change what persistence stores.
func logicRecordOf(n *treeNode) LogicDefinitionRecord {
	rec := LogicDefinitionRecord{Root: n.view.Root, Node: n.view.ID, Name: n.logic.Name}
	if n.logic.Needs != nil {
		rec.Needs = append([]string(nil), n.logic.Needs...)
	}
	if src, ok := n.logic.Program.Source(); ok {
		rec.If, rec.HasIf = src, true
	}
	return rec
}

// installLogicRecords appends the leaf's durable definition record and its
// explicit created-node entry (root, parent, ordinal) to the transition's
// logic projection, and latches the durable Delta bit exactly when the Add
// carries or targets logic: newly staged logic (the node itself or its
// subtree) OR a preexisting logic-bearing root branch (root.logicSubtree,
// set at Submit/validate, never recomputed from counters or Changed). A
// wholly legacy Add keeps its exact Created IDs but persists no logic rows.
// Called from install for every installed node, so Submit and Add both
// carry the exact engine-created identity list; legacy leaves contribute
// only their Created entry.
func installLogicRecords(n *treeNode, t *coreTransition) {
	t.Logic.Created = append(t.Logic.Created, LogicCreatedNode{
		Root: n.view.Root, Node: n.view.ID, Parent: n.view.Parent, Ordinal: n.view.Ordinal,
	})
	if n.logic != nil {
		t.Logic.Definitions = append(t.Logic.Definitions, logicRecordOf(n))
	}
	if n.logic != nil || n.logicSubtree || logicRoot(n).logicSubtree {
		t.Logic.Delta = true
	}
}

// recordAddRoots records the DIRECT appended roots of one accepted Add at
// their accepted parent ordinals. Persistence builds BatchAdditions and the
// durable delta from this list alone; the full Created list (nested
// descendants included) stays authoritative for update exclusion in memory.
func recordAddRoots(t *coreTransition, staged []*treeNode) {
	for _, c := range staged {
		t.Logic.AddRoots = append(t.Logic.AddRoots, LogicCreatedNode{
			Root: c.view.Root, Node: c.view.ID, Parent: c.view.Parent, Ordinal: c.view.Ordinal,
		})
	}
}

// decideLeaf runs at most one evaluation for a pending, cause-free leaf in
// an open subtree. It first waits until every declared direct need is
// terminal (design §4): an unresolved need returns with no state change,
// no evaluator call and no observation. Only then is one frozen fact set
// built and evaluated once — production through Program.Evaluate's default
// 65536-work ceiling, a positive test-only instrument budget through
// Program.EvaluateWithBudget. A false result skips with the Program's
// reason, an evaluation error (including budget exhaustion) fails the leaf
// unstarted, and true latches the decision so capacity rejection and retry
// never re-evaluate.
func (e *Engine) decideLeaf(n *treeNode, t *coreTransition) bool {
	if n.logic == nil || n.decided || n.view.State != StatePending || n.view.Cause != CauseNone || !e.decisionOpen(n) {
		return false
	}
	if n.logic.Program == nil {
		n.decided = true
		return false
	}
	for _, need := range n.logic.Needs {
		if sib := n.parent.logicNames[need]; sib == nil || !sib.view.State.Terminal() {
			return false
		}
	}
	// Gathering happens exactly once, here, after every explicit need is
	// terminal: one immutable, ordered fact set feeds this evaluation.
	facts := newLogicFactSet(n.logic.Needs, func(name string) (logic.StatusValue, bool) {
		return logicState(n.parent.logicNames[name].view.State), true
	})
	input := facts.evaluatorInput()
	var d logic.Decision
	if e.decisions != nil && e.decisions.budget > 0 {
		d = n.logic.Program.EvaluateWithBudget(input, e.decisions.budget)
	} else {
		d = n.logic.Program.Evaluate(input)
	}
	if e.decisions != nil && e.decisions.observe != nil {
		e.decisions.observe(n.view.ID, d.Outcome, d.Reason)
	}
	switch d.Outcome {
	case logic.Pending:
		return false
	case logic.Ready:
		n.decided = true
		return false
	case logic.Skip:
		n.decided = true
		r := d.Reason
		if r != reasonNeedsNotSuccessful && r != reasonConditionFalse {
			r = reasonConditionFalse
		}
		n.view.Outcome = Outcome{State: StateSkipped, Code: r}
		t.Logic.Decisions = append(t.Logic.Decisions, LogicDecisionRecord{Root: n.view.Root, Node: n.view.ID, State: StateSkipped, Reason: r})
		e.terminal(n, StateSkipped, t)
		return true
	default:
		n.decided = true
		n.view.Outcome = Outcome{State: StateFailed, Code: codeConditionError}
		t.Logic.Decisions = append(t.Logic.Decisions, LogicDecisionRecord{Root: n.view.Root, Node: n.view.ID, State: StateFailed, Reason: codeConditionError})
		e.terminal(n, StateFailed, t)
		return true
	}
}

// subtreeStopRetryable reports whether any node under id carries a failed
// control awaiting the cancel retry re-arm (tree_apply.go:55), so a
// redundant Stop must still be applied to re-issue it.
func (e *Engine) subtreeStopRetryable(id ID) bool {
	n := e.nodes[id]
	if n == nil {
		return false
	}
	var walk func(*treeNode) bool
	walk = func(p *treeNode) bool {
		if p.view.Control == ControlFailed {
			return true
		}
		for _, c := range p.children {
			if walk(c) {
				return true
			}
		}
		return false
	}
	return walk(n)
}

func (e *Engine) nodeCount(n *treeNode) int {
	total := 1
	for _, c := range n.children {
		total += e.nodeCount(c)
	}
	return total
}

func causeState(c Cause) State {
	switch c {
	case CauseStop:
		return StateCancelled
	case CauseTimeout:
		return StateTimedOut
	case CauseHostClosing:
		return StateInterrupted
	case CauseStopOnFail:
		return StateSkipped
	}
	return StateFailed
}
