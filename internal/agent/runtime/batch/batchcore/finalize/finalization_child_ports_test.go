// Package finalize tests for the child-owned ports moved from the agent
// root (task 225 finalwiring lane): the batch-root holds provider over a
// fake BatchRootHoldSource and RunFinalizationWait over a fake
// FinalizationWaitTurn backed by a real gate.
package finalize

import (
	"context"
	"database/sql"
	"errors"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/gate"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
	sessionfacade "github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// fakeHoldSource implements BatchRootHoldSource over canned keys, lease
// ledger entries and per-root owners.
type fakeHoldSource struct {
	keys       []BatchRootHoldOwnerKey
	leaseRoots map[jobbatch.ID]struct{}
	owners     map[jobbatch.ID]string
}

func (f *fakeHoldSource) OwnerKeys(kinds ...BatchRootHoldOwnerKind) []BatchRootHoldOwnerKey {
	var out []BatchRootHoldOwnerKey
	for _, key := range f.keys {
		for _, kind := range kinds {
			if key.Kind == kind {
				out = append(out, key)
				break
			}
		}
	}
	return out
}

func (f *fakeHoldSource) LeaseRoots() map[jobbatch.ID]struct{} { return f.leaseRoots }

func (f *fakeHoldSource) OwnerForRoot(root jobbatch.ID) string { return f.owners[root] }

func TestFinalizationBatchRootHoldsCountsOnlyOwnedRoots(t *testing.T) {
	source := &fakeHoldSource{
		keys: []BatchRootHoldOwnerKey{
			{Kind: BatchRootHoldOwnerRoot, Instance: "root-1"},
			{Kind: BatchRootHoldOwnerRoot, Instance: "root-2"},
			{Kind: BatchRootHoldOwnerRoot, Instance: "root-3"},
		},
		leaseRoots: map[jobbatch.ID]struct{}{"root-1": {}, "root-2": {}, "root-3": {}},
		owners:     map[jobbatch.ID]string{"root-1": "s1", "root-2": "s2", "root-3": "s1"},
	}
	count, err := NewFinalizationBatchRootHoldsProviderFromSource(source)(context.Background(), "s1")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("s1 owns root-1 and root-3: got %d, want 2", count)
	}
}

func TestFinalizationBatchRootHoldsConservativeExecutionOverCount(t *testing.T) {
	source := &fakeHoldSource{
		keys: []BatchRootHoldOwnerKey{
			{Kind: BatchRootHoldOwnerExecution, Instance: "exec-other-owner"},
		},
		leaseRoots: map[jobbatch.ID]struct{}{},
		owners:     map[jobbatch.ID]string{},
	}
	// One live execution of ANY owner counts as a hold of the queried owner.
	count, err := NewFinalizationBatchRootHoldsProviderFromSource(source)(context.Background(), "s1")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("execution hold must over-count: got %d, want 1", count)
	}
}

func TestFinalizationBatchRootHoldsEmptyObservationsAreZero(t *testing.T) {
	provider := NewFinalizationBatchRootHoldsProviderFromSource(&fakeHoldSource{})
	for _, owner := range []string{"s1", ""} {
		count, err := provider(context.Background(), owner)
		if err != nil || count != 0 {
			t.Fatalf("empty owner set for %q: got (%d, %v), want (0, nil)", owner, count, err)
		}
	}
	// An empty owner deterministically means zero owned holds even with
	// live keys.
	live := &fakeHoldSource{keys: []BatchRootHoldOwnerKey{
		{Kind: BatchRootHoldOwnerRoot, Instance: "root-1"},
	}, leaseRoots: map[jobbatch.ID]struct{}{"root-1": {}}, owners: map[jobbatch.ID]string{"root-1": "s1"}}
	if count, err := NewFinalizationBatchRootHoldsProviderFromSource(live)(context.Background(), ""); err != nil || count != 0 {
		t.Fatalf("empty owner session: got (%d, %v), want (0, nil)", count, err)
	}
}

func TestFinalizationTrackedProcessHoldsProviderContract(t *testing.T) {
	provider := NewFinalizationTrackedProcessHoldsProvider()
	// Empty owner deterministically means zero owned holds.
	if count, err := provider(context.Background(), ""); count != 0 || err != nil {
		t.Fatalf("empty owner: got (%d, %v), want (0, nil)", count, err)
	}
	// Register a REAL tracked process tree through the project's
	// process-tracking API (proctrack: Job Objects on Windows, process
	// groups elsewhere); the provider must observe it, and the count must
	// be exactly baseline+1 while the tree is live and baseline again after
	// unregistration (safe cleanup via t.Cleanup plus explicit untrack).
	baseline := sessionfacade.CountFinalizationTrackedProcessHolds()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = platform.Command(context.Background(), "ping", "-n", "30", "127.0.0.1")
	} else {
		cmd = platform.Command(context.Background(), "sleep", "30")
		makeProcessGroupLeader(cmd)
	}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn live victim process: %v", err)
	}
	// Register the cleanup BEFORE tracking so a TrackProcessTree failure
	// still kills and joins the victim: Process.Wait is the project-safe
	// join for a platform.Command process we started ourselves, and it
	// runs deterministically at test teardown.
	t.Cleanup(func() {
		proctrack.UntrackProcessTree(cmd.Process.Pid)
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	if err := proctrack.TrackProcessTree(cmd.Process.Pid); err != nil {
		t.Fatalf("TrackProcessTree: %v", err)
	}
	if count, err := provider(context.Background(), "s1"); err != nil {
		t.Fatalf("named owner with live tracked tree: %v", err)
	} else if count != baseline+1 {
		t.Fatalf("live tracked tree must raise the count to exactly baseline+1: got %d, want %d", count, baseline+1)
	}
	// An empty owner is zero holds even while a tracked tree is live.
	if count, err := provider(context.Background(), ""); err != nil || count != 0 {
		t.Fatalf("empty owner with a live tracked tree: got (%d, %v), want (0, nil)", count, err)
	}
	proctrack.UntrackProcessTree(cmd.Process.Pid)
	if count, err := provider(context.Background(), "s1"); err != nil {
		t.Fatalf("named owner after untrack: %v", err)
	} else if count != baseline {
		t.Fatalf("physical teardown must return the count to baseline: got %d, want %d", count, baseline)
	}
	// A canceled context fails closed with the context error.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	count, err := provider(ctx, "s1")
	if count != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx: got (%d, %v), want (0, context.Canceled)", count, err)
	}
}

func TestFinalizationBatchRootHoldsFailClosedOnMissingLedger(t *testing.T) {
	// A live root-kind capability owner that the lease ledger does not know
	// makes the per-owner count uncomputable.
	orphan := &fakeHoldSource{
		keys:       []BatchRootHoldOwnerKey{{Kind: BatchRootHoldOwnerRoot, Instance: "root-x"}},
		leaseRoots: map[jobbatch.ID]struct{}{},
		owners:     map[jobbatch.ID]string{},
	}
	count, err := NewFinalizationBatchRootHoldsProviderFromSource(orphan)(context.Background(), "s1")
	if count != 0 || err == nil {
		t.Fatalf("root outside the ledger: got (%d, %v), want (0, error)", count, err)
	}
	if !errors.Is(err, FinalizationHoldsUnattributableError()) {
		t.Fatalf("error must be unattributable sentinel: %v", err)
	}
	// A ledger entry with no recorded owning session also fails closed.
	forgetful := &fakeHoldSource{
		keys:       []BatchRootHoldOwnerKey{{Kind: BatchRootHoldOwnerRoot, Instance: "root-y"}},
		leaseRoots: map[jobbatch.ID]struct{}{"root-y": {}},
		owners:     map[jobbatch.ID]string{},
	}
	count, err = NewFinalizationBatchRootHoldsProviderFromSource(forgetful)(context.Background(), "s1")
	if count != 0 || err == nil {
		t.Fatalf("owner not recorded: got (%d, %v), want (0, error)", count, err)
	}
	if !errors.Is(err, FinalizationHoldsUnattributableError()) {
		t.Fatalf("error must be unattributable sentinel: %v", err)
	}
}

func TestFinalizationBatchRootHoldsHonoursCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	count, err := NewFinalizationBatchRootHoldsProviderFromSource(&fakeHoldSource{})(ctx, "s1")
	if count != 0 || err == nil {
		t.Fatalf("cancelled ctx: got (%d, %v), want (0, error)", count, err)
	}
}

func TestFinalizationBatchRootHoldsNilSourceIsRegistryUnreadable(t *testing.T) {
	var source BatchRootHoldSource
	count, err := NewFinalizationBatchRootHoldsProviderFromSource(source)(context.Background(), "s1")
	if count != 0 || err == nil {
		t.Fatalf("nil source: got (%d, %v), want (0, error)", count, err)
	}
	if !errors.Is(err, FinalizationHoldsRegistryUnreadableError()) {
		t.Fatalf("error must wrap registry-unreadable sentinel: %v", err)
	}
}

// fakeWaitTurn implements FinalizationWaitTurn over a real gate plus a
// canned facts reader; Stamp/Candidate are fixed by the test.
type fakeWaitTurn struct {
	execution *FinalizationExecution
	stamp     gate.Stamp
	candidate gate.Candidate
	published int
	composed  int
}

func (f *fakeWaitTurn) Execution() *FinalizationExecution { return f.execution }
func (f *fakeWaitTurn) Stamp() gate.Stamp                 { return f.stamp }
func (f *fakeWaitTurn) Candidate() gate.Candidate         { return f.candidate }
func (f *fakeWaitTurn) SessionID() string                 { return "s1" }
func (f *fakeWaitTurn) Publish(scopeChanged *bool) func(context.Context, gate.Candidate) error {
	return func(context.Context, gate.Candidate) error {
		*scopeChanged = false
		f.published++
		return nil
	}
}

func (f *fakeWaitTurn) Compose(context.Context, *FinalizationExecution) error {
	f.composed++
	return nil
}

func quietFactsReader(context.Context) (gate.Facts, error) {
	return gate.Facts{Complete: true}, nil
}

func heldQuestionFactsReader(context.Context) (gate.Facts, error) {
	return gate.Facts{Complete: true, HeldQuestion: true}, nil
}

func newWaitTurn(t *testing.T, read func(context.Context) (gate.Facts, error)) *fakeWaitTurn {
	t.Helper()
	g := gate.New(1)
	stamp, err := g.BeginCandidate(context.Background(), read)
	if err != nil {
		t.Fatalf("BeginCandidate: %v", err)
	}
	return &fakeWaitTurn{
		execution: &FinalizationExecution{
			SessionID: "s1",
			LogicalID: "l1",
			Gate:      g,
			Read:      read,
		},
		stamp:     stamp,
		candidate: gate.Candidate{MessageID: "message", Hash: "hash"},
	}
}

func TestRunFinalizationWaitAcceptsQuietCandidate(t *testing.T) {
	turn := newWaitTurn(t, quietFactsReader)
	var phases []FinalizationWaitPhase
	err := RunFinalizationWait(context.Background(), turn, FinalizationWaitLoopDeps{
		PollInterval:      time.Millisecond,
		MaxRecompositions: -1,
		OnState:           func(st FinalizationWaitStatus) { phases = append(phases, st.Phase) },
	})
	if err != nil {
		t.Fatalf("quiet wait must accept: %v", err)
	}
	if len(phases) == 0 || phases[len(phases)-1] != FinalizationPhaseAccepted {
		t.Fatalf("last phase must be accepted: %v", phases)
	}
	if turn.published != 1 {
		t.Fatalf("acceptance must publish exactly once: got %d", turn.published)
	}
	if turn.composed != 0 {
		t.Fatalf("a quiet candidate needs no recomposition: got %d", turn.composed)
	}
}

func TestRunFinalizationWaitPausesOnHeldQuestion(t *testing.T) {
	turn := newWaitTurn(t, heldQuestionFactsReader)
	err := RunFinalizationWait(context.Background(), turn, FinalizationWaitLoopDeps{
		PollInterval:      time.Millisecond,
		MaxRecompositions: -1,
	})
	var awaiting *agentcall.AwaitingAnswerError
	if !errors.As(err, &awaiting) {
		t.Fatalf("held question must pause the turn: %v", err)
	}
	if awaiting.SessionID != "s1" {
		t.Fatalf("pause must carry the session id: %q", awaiting.SessionID)
	}
	if awaiting.Question != FinalizationHeldQuestionText {
		t.Fatalf("pause question text must be the stable constant: %q", awaiting.Question)
	}
	if turn.published != 0 {
		t.Fatalf("a pause must not publish: got %d", turn.published)
	}
}

func TestRunFinalizationWaitRefusesMissingExecution(t *testing.T) {
	turn := &fakeWaitTurn{}
	err := RunFinalizationWait(context.Background(), turn, FinalizationWaitLoopDeps{})
	if !errors.Is(err, gate.ErrFinalizationFactsUnavailable) {
		t.Fatalf("nil execution must fail closed with facts-unavailable: %v", err)
	}
}

func TestRunFinalizationWaitRefusesRecompositionWhenForbidden(t *testing.T) {
	// Begin the candidate against a quiet stamp, then make the stamp stale
	// deterministically by moving the durable revision before sealing: the
	// facts stay quiet, so TrySeal answers Compose, which the loop must
	// refuse when MaxRecompositions is 0 (legally forbids recomposition).
	g := gate.New(1)
	durable := uint64(1)
	facts := func(context.Context) (gate.Facts, error) {
		return gate.Facts{Complete: true, DurableRevision: durable}, nil
	}
	stamp, err := g.BeginCandidate(context.Background(), facts)
	if err != nil {
		t.Fatalf("BeginCandidate: %v", err)
	}
	durable = 2
	turn := &fakeWaitTurn{
		execution: &FinalizationExecution{
			SessionID: "s1",
			LogicalID: "l1",
			Gate:      g,
			Read:      facts,
		},
		stamp:     stamp,
		candidate: gate.Candidate{MessageID: "message", Hash: "hash"},
	}
	err = RunFinalizationWait(context.Background(), turn, FinalizationWaitLoopDeps{
		PollInterval:      time.Millisecond,
		MaxRecompositions: 0,
	})
	if !errors.Is(err, FinalizationRecomposeLimitError()) {
		t.Fatalf("recompose with a zero budget must return the limit sentinel: %v", err)
	}
	if turn.composed != 0 {
		t.Fatalf("a forbidden recomposition must not compose: got %d", turn.composed)
	}
	if turn.published != 0 {
		t.Fatalf("a refused recomposition must not publish: got %d", turn.published)
	}
}

// --- FinalizationComponent unit tests over fake ports (task 225 finalwiring
// --- lane: the wiring component state is child-owned; every exported API is
// --- covered here with fakes; each test names its production revert-check).

// fakeRecordPort implements FinalizationRecordPort with canned answers and
// delegation counters.
type fakeRecordPort struct {
	snapshot     session.AgentFinalizationRecord
	snapshotErr  error
	questions    int
	questionsErr error
	beginTxFn    func(context.Context) (*sql.Tx, error)
	retireCalls  int
	cancelCalls  int
}

func (f *fakeRecordPort) Snapshot(context.Context, session.AgentFinalizationIdentity) (session.AgentFinalizationRecord, error) {
	return f.snapshot, f.snapshotErr
}

func (f *fakeRecordPort) RetireStaleActive(context.Context, string, string) (int, error) {
	f.retireCalls++
	return 1, nil
}

func (f *fakeRecordPort) RetireCancelledLogical(context.Context, string, string) (int, error) {
	f.cancelCalls++
	return 1, nil
}

func (f *fakeRecordPort) PendingChildQuestions(context.Context, string) (int, error) {
	return f.questions, f.questionsErr
}

func (f *fakeRecordPort) BeginTx(ctx context.Context) (*sql.Tx, error) {
	if f.beginTxFn != nil {
		return f.beginTxFn(ctx)
	}
	return nil, errors.New("no transaction in this fake")
}

// fakeScopeFacts implements FinalizationScopeFactsPort over canned counters.
type fakeScopeFacts struct {
	complete      bool
	descendants   int
	physicalHolds int
	reactionDebt  int
	queuedCalls   int
	sealFactsErr  error
	builtFor      []string
}

func (f *fakeScopeFacts) ScopeFacts(owner string) session.AgentFinalizationScopeReader {
	f.builtFor = append(f.builtFor, owner)
	return fakeScopeReader{f: f}
}

type fakeScopeReader struct{ f *fakeScopeFacts }

func (r fakeScopeReader) FinalizationSealScopeFacts(context.Context, *sql.Tx) (session.AgentFinalizationScopeFacts, error) {
	if r.f.sealFactsErr != nil {
		return session.AgentFinalizationScopeFacts{}, r.f.sealFactsErr
	}
	return session.AgentFinalizationScopeFacts{
		Complete:          r.f.complete,
		ActiveDescendants: r.f.descendants,
		PhysicalHolds:     r.f.physicalHolds,
		ReactionDebt:      r.f.reactionDebt,
		QueuedCalls:       r.f.queuedCalls,
	}, nil
}

// fakeTurn implements FinalizationTurnPort with call counters.
type fakeTurn struct {
	hasExecution bool
	finalizeErr  error
	finalizeRuns int
}

func (f *fakeTurn) HasExecution() bool { return f.hasExecution }

func (f *fakeTurn) Finalize(context.Context) error {
	f.finalizeRuns++
	return f.finalizeErr
}

// newComponentFixture builds a real-DB fixture plus a live message service:
// enough for the component factory (which refuses nil messages) and for
// BeginTx in the facts tests.
func newComponentFixture(t *testing.T) (*queueFinalizationFixture, message.Service) {
	t.Helper()
	fixture := newQueueFinalizationFixture(t)
	messages := message.NewService(db.New(fixture.conn))
	return fixture, messages
}

// TestNewFinalizationComponentFailsClosedOnMissingCollaborators pins the
// factory fail-closed contract: a partially installable dependency set is
// refused, never silently assembled.
// Revert: remove any one nil check in NewFinalizationComponent -> err is nil
// -> require.Error fails.
func TestNewFinalizationComponentFailsClosedOnMissingCollaborators(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	base := FinalizationComponentDeps{Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn)}
	for name, mutate := range map[string]func(*FinalizationComponentDeps){
		"conn":         func(d *FinalizationComponentDeps) { d.Conn = nil },
		"messages":     func(d *FinalizationComponentDeps) { d.Messages = nil },
		"notice store": func(d *FinalizationComponentDeps) { d.NoticeStore = nil },
	} {
		deps := base
		mutate(&deps)
		if _, err := NewFinalizationComponent(deps); err == nil {
			t.Fatalf("missing %s must refuse the assembly", name)
		}
	}
}

// TestNewFinalizationComponentHooksInertWithoutBindScope pins the inert
// shape: without a BindScope hook no hook is installed, the hook set
// validates as fully empty, CancelSession is silent, and the poll falls
// back to the default cadence.
// Revert: remove the DefaultFinalizationPollInterval fallback -> Poll() is 0
// -> the >0 check fails.
func TestNewFinalizationComponentHooksInertWithoutBindScope(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	component, err := NewFinalizationComponent(FinalizationComponentDeps{Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn)})
	if err != nil {
		t.Fatalf("inert assembly: %v", err)
	}
	if component.BindScopeHook() != nil || component.RecoverScopeHook() != nil || component.FinalizeTurnHook() != nil {
		t.Fatalf("no BindScope hook must keep every hook unset")
	}
	if err := component.ValidateHooks(); err != nil {
		t.Fatalf("the fully empty hook set validates: %v", err)
	}
	component.CancelSession("owner") // must stay silent
	if component.Poll() != DefaultFinalizationPollInterval {
		t.Fatalf("zero poll must fall back to the default: got %v", component.Poll())
	}
	if component.Store() == nil || component.Conn() == nil || component.NoticeStore() == nil || component.Settler() == nil || component.Cancel() == nil {
		t.Fatalf("the default collaborators must be assembled")
	}
	// A partially filled set is refused by naming the unset hooks.
	component.SetBindScopeHook(func(context.Context, agentcall.SessionAgentCall) error { return nil })
	err = component.ValidateHooks()
	if !errors.Is(err, FinalizationHooksIncompleteError()) {
		t.Fatalf("a partially filled hook set must be refused: %v", err)
	}
	// Revert: remove the SetAuthorities passthrough -> the lookup returns nil
	// -> require.Same fails.
	registry := NewFinalizationAuthorityRegistry()
	component.SetAuthorities(registry)
	if component.Authorities() != registry {
		t.Fatalf("SetAuthorities must replace the registry")
	}
}

// TestFinalizationComponentReadFactsMapsPorts pins the durable-facts adapter
// field mapping over fake ports, plus the fail-closed refusals.
// Revert: drop any field of the gate.Facts mapping in ReadFacts -> the
// corresponding require.Equal fails; drop the incomplete-facts refusal ->
// require.ErrorIs(ErrFinalizationFactsUnavailable) fails.
func TestFinalizationComponentReadFactsMapsPorts(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	record := &fakeRecordPort{
		snapshot: session.AgentFinalizationRecord{
			AgentFinalizationIdentity: session.AgentFinalizationIdentity{SessionID: "owner", LogicalCallID: "logical", Generation: 1},
			Revision:                  5, OpenTickets: 2, Cancelled: true,
		},
		questions: 1,
	}
	scope := &fakeScopeFacts{complete: true, descendants: 3, physicalHolds: 7, reactionDebt: 9, queuedCalls: 5}
	record.beginTxFn = func(ctx context.Context) (*sql.Tx, error) { return fixture.conn.BeginTx(ctx, nil) }
	component, err := NewFinalizationComponent(FinalizationComponentDeps{
		Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn),
		Record: record, ScopeFacts: scope,
	})
	if err != nil {
		t.Fatalf("assembly: %v", err)
	}
	identity := session.AgentFinalizationIdentity{SessionID: "owner", LogicalCallID: "logical", Generation: 1}
	facts, err := component.ReadFacts(context.Background(), identity)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if facts.DurableRevision != 5 || facts.Own != 2 || !facts.Cancelled || !facts.HeldQuestion {
		t.Fatalf("durable/notice fields must map: %+v", facts)
	}
	if facts.Descendants != 3 || facts.PhysicalHolds != 7 || facts.Debt != 9 || facts.QueuedCalls != 5 || !facts.Complete {
		t.Fatalf("scope fields must map: %+v", facts)
	}
	if len(scope.builtFor) == 0 || scope.builtFor[0] != "owner" {
		t.Fatalf("the scope reader must be bound to the owner session: %v", scope.builtFor)
	}
	// The empty identity is refused without touching the ports.
	if _, err := component.ReadFacts(context.Background(), session.AgentFinalizationIdentity{}); !errors.Is(err, gate.ErrFinalizationFactsUnavailable) {
		t.Fatalf("empty identity must be refused: %v", err)
	}
	// Incomplete scope facts fail closed.
	scope.complete = false
	if _, err := component.ReadFacts(context.Background(), identity); !errors.Is(err, gate.ErrFinalizationFactsUnavailable) {
		t.Fatalf("incomplete facts must fail closed: %v", err)
	}
	scope.complete = true
	// The pending-question error is wrapped, not swallowed.
	record.questionsErr = errors.New("notice read failed")
	if _, err := component.ReadFacts(context.Background(), identity); !errors.Is(err, record.questionsErr) {
		t.Fatalf("question read error must surface: %v", err)
	}
	record.questionsErr = nil
	// The durable snapshot error is wrapped, not swallowed.
	record.snapshotErr = errors.New("row gone")
	if _, err := component.ReadFacts(context.Background(), identity); !errors.Is(err, record.snapshotErr) {
		t.Fatalf("snapshot error must surface: %v", err)
	}
	record.snapshotErr = nil
	// A nil component and nil ports stay fail-closed.
	var nilComponent *FinalizationComponent
	if _, err := nilComponent.ReadFacts(context.Background(), identity); !errors.Is(err, gate.ErrFinalizationFactsUnavailable) {
		t.Fatalf("nil component must fail closed: %v", err)
	}
}

// TestFinalizationComponentRetireDelegatesToRecordPort pins the record-port
// delegation of the retire helpers.
// Revert: stop calling c.record.RetireStaleActive/RetireCancelledLogical ->
// the counters stay 0 -> the require.Equal(1, ...) checks fail.
func TestFinalizationComponentRetireDelegatesToRecordPort(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	record := &fakeRecordPort{}
	component, err := NewFinalizationComponent(FinalizationComponentDeps{
		Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn),
		Record: record,
	})
	if err != nil {
		t.Fatalf("assembly: %v", err)
	}
	ctx := context.Background()
	if n, err := component.RetireStaleActive(ctx, "owner", "keep"); err != nil || n != 1 {
		t.Fatalf("RetireStaleActive: got (%d, %v)", n, err)
	}
	if n, err := component.RetireCancelledLogical(ctx, "owner", "logical"); err != nil || n != 1 {
		t.Fatalf("RetireCancelledLogical: got (%d, %v)", n, err)
	}
	if record.retireCalls != 1 || record.cancelCalls != 1 {
		t.Fatalf("each retire must reach the record port exactly once: %+v", record)
	}
}

// TestFinalizationComponentNewExecutionOwnsAndInherits pins the per-call
// execution construction over a real bound authority: only the call owning
// the matching session authority gets one.
// Revert: remove the own-session authority search in NewExecution -> the
// owning call gets a nil execution -> require.NotNil fails.
func TestFinalizationComponentNewExecutionOwnsAndInherits(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	component, err := NewFinalizationComponent(FinalizationComponentDeps{
		Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn),
		ScopeFacts: &fakeScopeFacts{complete: true},
	})
	if err != nil {
		t.Fatalf("assembly: %v", err)
	}
	own := agentcall.SessionAgentCall{SessionID: fixture.identity.SessionID, LogicalCallID: fixture.identity.LogicalCallID}
	own.FinalizationAuthorities = fixture.snapshot
	exec, err := component.NewExecution(own)
	if err != nil {
		t.Fatalf("own execution: %v", err)
	}
	if exec == nil {
		t.Fatal("a call owning its session authority must get an execution")
	}
	if exec.SessionID != fixture.identity.SessionID || exec.LogicalID != fixture.identity.LogicalCallID {
		t.Fatalf("execution identity mismatch: %+v", exec)
	}
	if exec.Gate == nil || exec.Gate.Epoch() != uint64(fixture.identity.Generation) {
		t.Fatalf("the gate epoch is the durable generation: %+v", exec.Gate)
	}
	if exec.Scope.Identity != fixture.identity || exec.ScopeFacts == nil || exec.Read == nil {
		t.Fatalf("scope and facts closures must be installed: %+v", exec)
	}
	// A call with no finalization requirement stays inert.
	if exec, err := component.NewExecution(agentcall.SessionAgentCall{SessionID: fixture.identity.SessionID, LogicalCallID: fixture.identity.LogicalCallID}); err != nil || exec != nil {
		t.Fatalf("a call without a requirement must stay inert: (%v, %v)", exec, err)
	}
	// A descendant inheriting a foreign authority stays inert.
	if exec, err := component.NewExecution(agentcall.SessionAgentCall{SessionID: "child", LogicalCallID: "child-call", FinalizationAuthorities: fixture.snapshot}); err != nil || exec != nil {
		t.Fatalf("a foreign-authority descendant must stay inert: (%v, %v)", exec, err)
	}
}

// TestFinalizationComponentStartExecutionRegistersAndRefusedBindLeavesRegistry
// pins the driver start: the execution is installed in the context and
// registered for cancellation; a refused bind propagates and leaves the
// registry empty.
// Revert: remove the c.cancel.Register call in StartExecution -> the
// registry stays empty and CancelSession no longer cancels the gate ->
// require.ErrorIs(context.Canceled) fails; remove the BindScope call -> the
// refused bind no longer propagates and require.Error fails.
func TestFinalizationComponentStartExecutionRegistersAndRefusedBindLeavesRegistry(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	component, err := NewFinalizationComponent(FinalizationComponentDeps{
		Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn),
		BindScope:  func(context.Context, agentcall.SessionAgentCall) error { return nil },
		Record:     &fakeRecordPort{beginTxFn: func(ctx context.Context) (*sql.Tx, error) { return fixture.conn.BeginTx(ctx, nil) }},
		ScopeFacts: &fakeScopeFacts{complete: true},
	})
	if err != nil {
		t.Fatalf("assembly: %v", err)
	}
	call := agentcall.SessionAgentCall{SessionID: fixture.identity.SessionID, LogicalCallID: fixture.identity.LogicalCallID}
	call.FinalizationAuthorities = fixture.snapshot
	execCtx, unregister, err := component.StartExecution(fixture.boundCtx, call)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	exec := FinalizationExecutionFor(execCtx, call)
	if exec == nil {
		t.Fatal("the execution must be installed in the context")
	}
	// The registered execution is cancellable through the session interrupt.
	component.CancelSession(fixture.identity.SessionID)
	if _, _, err := exec.Gate.WaitState(context.Background(), exec.Read); !errors.Is(err, context.Canceled) {
		t.Fatalf("CancelSession must reach the registered gate: %v", err)
	}
	unregister()
	// A refused bind propagates and leaves the registry empty.
	component.SetBindScopeHook(func(context.Context, agentcall.SessionAgentCall) error { return errors.New("bind refused") })
	if _, _, err := component.StartExecution(fixture.boundCtx, call); err == nil || !strings.Contains(err.Error(), "bind refused") {
		t.Fatalf("a refused bind must propagate: %v", err)
	}
	// Revert: widen FinalizationCancelRegistry with an exported Len instead of
	// failing closed -> this oracle changes; the private map read stays.
	registered := reflect.ValueOf(component.Cancel()).Elem().FieldByName("byKey")
	if !registered.IsValid() {
		t.Fatal("cancel registry map field exists")
	}
	if registered.Len() != 0 {
		t.Fatalf("a failed start must not register anything: %d", registered.Len())
	}
}

// TestFinalizationComponentFinalizeTurnPolicy pins the finalize-turn policy:
// a turn without an execution takes the legacy path silently, a turn with
// one runs its Finalize and propagates the outcome, and nil is safe.
// Revert: remove the !turn.HasExecution() guard in FinalizeTurn -> the
// legacy turn gets its Finalize invoked -> require.Zero(run) fails.
func TestFinalizationComponentFinalizeTurnPolicy(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	component, err := NewFinalizationComponent(FinalizationComponentDeps{
		Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn),
		BindScope: func(context.Context, agentcall.SessionAgentCall) error { return nil },
	})
	if err != nil {
		t.Fatalf("assembly: %v", err)
	}
	legacy := &fakeTurn{hasExecution: false}
	if err := component.FinalizeTurn(context.Background(), legacy); err != nil {
		t.Fatalf("legacy turn: %v", err)
	}
	if legacy.finalizeRuns != 0 {
		t.Fatalf("a turn without an execution must not finalize: %d", legacy.finalizeRuns)
	}
	failing := &fakeTurn{hasExecution: true, finalizeErr: errors.New("seal failed")}
	if err := component.FinalizeTurn(context.Background(), failing); !errors.Is(err, failing.finalizeErr) {
		t.Fatalf("the finalize outcome must propagate: %v", err)
	}
	if failing.finalizeRuns != 1 {
		t.Fatalf("an execution-carrying turn must finalize exactly once: %d", failing.finalizeRuns)
	}
	if err := component.FinalizeTurn(context.Background(), nil); err != nil {
		t.Fatalf("nil turn: %v", err)
	}
	var nilComponent *FinalizationComponent
	if err := nilComponent.FinalizeTurn(context.Background(), &fakeTurn{hasExecution: true}); err != nil {
		t.Fatalf("nil component: %v", err)
	}
}

// TestFinalizationInertComponentStartsNoExecution pins the inert assembly (no
// BindScope): StartExecution is a no-op that hands the context back and a
// callable release, instead of calling a missing bind hook.
// Revert: drop the c.bindScope == nil guard in StartExecution -> nil func call
// panics.
func TestFinalizationInertComponentStartsNoExecution(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	component, err := NewFinalizationComponent(FinalizationComponentDeps{
		Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn),
	})
	if err != nil {
		t.Fatalf("assembly: %v", err)
	}
	ctx := context.Background()
	got, release, err := component.StartExecution(ctx, agentcall.SessionAgentCall{})
	if err != nil || got != ctx || release == nil {
		t.Fatalf("inert StartExecution = (%v, release nil=%v, %v), want the same context, a release and no error", got, release == nil, err)
	}
	release()
}
