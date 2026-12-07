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
	keys            []BatchRootHoldOwnerKey
	leaseRoots      map[jobbatch.ID]struct{}
	owners          map[jobbatch.ID]string
	ownerKeysCalls  int
	leaseRootsCalls int
	ownerForRootIDs []jobbatch.ID
}

func (f *fakeHoldSource) OwnerKeys(kinds ...BatchRootHoldOwnerKind) []BatchRootHoldOwnerKey {
	f.ownerKeysCalls++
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

func (f *fakeHoldSource) LeaseRoots() map[jobbatch.ID]struct{} {
	f.leaseRootsCalls++
	return f.leaseRoots
}

func (f *fakeHoldSource) OwnerForRoot(root jobbatch.ID) string {
	f.ownerForRootIDs = append(f.ownerForRootIDs, root)
	return f.owners[root]
}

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
	if source.ownerKeysCalls != 1 || source.leaseRootsCalls != 1 || len(source.ownerForRootIDs) != 3 {
		t.Fatalf("port calls = (keys %d, ledger %d, owners %v), want (1, 1, 3 reads)",
			source.ownerKeysCalls, source.leaseRootsCalls, source.ownerForRootIDs)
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
	if source.ownerKeysCalls != 1 || source.leaseRootsCalls != 1 || len(source.ownerForRootIDs) != 0 {
		t.Fatalf("execution over-count must not attribute roots: %+v", source)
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
	// An empty owner deterministically means zero owned holds, even live.
	live := &fakeHoldSource{keys: []BatchRootHoldOwnerKey{
		{Kind: BatchRootHoldOwnerRoot, Instance: "root-1"},
	}, leaseRoots: map[jobbatch.ID]struct{}{"root-1": {}}, owners: map[jobbatch.ID]string{"root-1": "s1"}}
	if count, err := NewFinalizationBatchRootHoldsProviderFromSource(live)(context.Background(), ""); err != nil || count != 0 {
		t.Fatalf("empty owner session: got (%d, %v), want (0, nil)", count, err)
	}
	if live.ownerKeysCalls != 0 || live.leaseRootsCalls != 0 || len(live.ownerForRootIDs) != 0 {
		t.Fatalf("empty owner must not observe the registries: %+v", live)
	}
}

func TestFinalizationTrackedProcessHoldsProviderContract(t *testing.T) {
	provider := NewFinalizationTrackedProcessHoldsProvider()
	if count, err := provider(context.Background(), ""); count != 0 || err != nil {
		t.Fatalf("empty owner: got (%d, %v), want (0, nil)", count, err)
	}
	// Register a REAL tracked process tree via proctrack (Job Objects on
	// Windows, process groups elsewhere): exactly baseline+1 while live,
	// baseline again after unregistration.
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
	// Cleanup registers BEFORE tracking so a failed TrackProcessTree still
	// kills and joins the victim (Process.Wait) at teardown.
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
	if count, err := provider(context.Background(), ""); err != nil || count != 0 {
		t.Fatalf("empty owner with a live tracked tree: got (%d, %v), want (0, nil)", count, err)
	}
	proctrack.UntrackProcessTree(cmd.Process.Pid)
	if count, err := provider(context.Background(), "s1"); err != nil {
		t.Fatalf("named owner after untrack: %v", err)
	} else if count != baseline {
		t.Fatalf("physical teardown must return the count to baseline: got %d, want %d", count, baseline)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	count, err := provider(ctx, "s1")
	if count != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx: got (%d, %v), want (0, context.Canceled)", count, err)
	}
}

func TestFinalizationBatchRootHoldsFailClosedOnMissingLedger(t *testing.T) {
	// A live root-kind owner unknown to the lease ledger is uncomputable.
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
	if orphan.ownerKeysCalls != 1 || orphan.leaseRootsCalls != 1 || len(orphan.ownerForRootIDs) != 0 {
		t.Fatalf("orphan must stop before attribution: %+v", orphan)
	}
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
	if forgetful.ownerKeysCalls != 1 || forgetful.leaseRootsCalls != 1 || len(forgetful.ownerForRootIDs) != 1 {
		t.Fatalf("forgetful ledger must reach the owner read once: %+v", forgetful)
	}
}

func TestFinalizationBatchRootHoldsHonoursCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled := &fakeHoldSource{}
	count, err := NewFinalizationBatchRootHoldsProviderFromSource(cancelled)(ctx, "s1")
	if count != 0 || err == nil {
		t.Fatalf("cancelled ctx: got (%d, %v), want (0, error)", count, err)
	}
	if cancelled.ownerKeysCalls != 0 || cancelled.leaseRootsCalls != 0 || len(cancelled.ownerForRootIDs) != 0 {
		t.Fatalf("cancelled ctx must not observe the registries: %+v", cancelled)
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
	// publishCalls counts Publish invocations; published counts closure runs.
	executionCalls int
	stampCalls     int
	candidateCalls int
	sessionIDCalls int
	publishCalls   int
}

func (f *fakeWaitTurn) Execution() *FinalizationExecution {
	f.executionCalls++
	return f.execution
}

func (f *fakeWaitTurn) Stamp() gate.Stamp {
	f.stampCalls++
	return f.stamp
}

func (f *fakeWaitTurn) Candidate() gate.Candidate {
	f.candidateCalls++
	return f.candidate
}

func (f *fakeWaitTurn) SessionID() string {
	f.sessionIDCalls++
	return "s1"
}

func (f *fakeWaitTurn) Publish(scopeChanged *bool) func(context.Context, gate.Candidate) error {
	f.publishCalls++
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
	if turn.executionCalls != 1 || turn.stampCalls != 1 || turn.candidateCalls != 1 ||
		turn.publishCalls != 1 || turn.sessionIDCalls != 0 {
		t.Fatalf("accepted-run port calls = (exec %d, stamp %d, cand %d, pub %d, sid %d), want (1, 1, 1, 1, 0)",
			turn.executionCalls, turn.stampCalls, turn.candidateCalls, turn.publishCalls, turn.sessionIDCalls)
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
	if turn.sessionIDCalls != 1 || turn.publishCalls != 1 || turn.executionCalls != 1 ||
		turn.stampCalls != 1 || turn.candidateCalls != 1 || turn.composed != 0 {
		t.Fatalf("paused-run port calls = (exec %d, stamp %d, cand %d, pub %d, sid %d), want (1, 1, 1, 1, 1)",
			turn.executionCalls, turn.stampCalls, turn.candidateCalls, turn.publishCalls, turn.sessionIDCalls)
	}
}

func TestRunFinalizationWaitRefusesMissingExecution(t *testing.T) {
	turn := &fakeWaitTurn{}
	err := RunFinalizationWait(context.Background(), turn, FinalizationWaitLoopDeps{})
	if !errors.Is(err, gate.ErrFinalizationFactsUnavailable) {
		t.Fatalf("nil execution must fail closed with facts-unavailable: %v", err)
	}
	if turn.executionCalls != 1 || turn.publishCalls != 0 || turn.stampCalls != 0 ||
		turn.candidateCalls != 0 || turn.published != 0 {
		t.Fatalf("nil-execution refusal must stop after the execution read: %+v", turn)
	}
}

func TestRunFinalizationWaitRefusesRecompositionWhenForbidden(t *testing.T) {
	// Begin on quiet facts, then move the durable revision before sealing:
	// facts stay quiet, so TrySeal answers Compose, refused at budget 0.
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
	if turn.executionCalls != 1 || turn.stampCalls != 1 || turn.candidateCalls != 1 ||
		turn.publishCalls != 1 || turn.sessionIDCalls != 0 {
		t.Fatalf("refused-recomposition port calls = (exec %d, stamp %d, cand %d, pub %d, sid %d), want (1, 1, 1, 1, 0)",
			turn.executionCalls, turn.stampCalls, turn.candidateCalls, turn.publishCalls, turn.sessionIDCalls)
	}
}

// --- FinalizationComponent unit tests over fake ports (task 225 finalwiring
// --- lane: the wiring component state is child-owned; every exported API is
// --- covered here with fakes; each test names its production revert-check).

// fakeRecordPort implements FinalizationRecordPort with canned answers and
// delegation counters.
type fakeRecordPort struct {
	snapshot       session.AgentFinalizationRecord
	snapshotErr    error
	questions      int
	questionsErr   error
	beginTxFn      func(context.Context) (*sql.Tx, error)
	retireCalls    int
	cancelCalls    int
	snapshotCalls  int
	questionsCalls int
	beginTxCount   int
}

func (f *fakeRecordPort) Snapshot(context.Context, session.AgentFinalizationIdentity) (session.AgentFinalizationRecord, error) {
	f.snapshotCalls++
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
	f.questionsCalls++
	return f.questions, f.questionsErr
}

func (f *fakeRecordPort) BeginTx(ctx context.Context) (*sql.Tx, error) {
	f.beginTxCount++
	if f.beginTxFn != nil {
		return f.beginTxFn(ctx)
	}
	return nil, errors.New("no transaction in this fake")
}

// fakeScopeFacts implements FinalizationScopeFactsPort over canned counters.
type fakeScopeFacts struct {
	complete        bool
	descendants     int
	physicalHolds   int
	reactionDebt    int
	queuedCalls     int
	sealFactsErr    error
	builtFor        []string
	scopeFactsCalls int
	sealFactsCalls  int
}

func (f *fakeScopeFacts) ScopeFacts(owner string) session.AgentFinalizationScopeReader {
	f.scopeFactsCalls++
	f.builtFor = append(f.builtFor, owner)
	return fakeScopeReader{f: f}
}

type fakeScopeReader struct{ f *fakeScopeFacts }

func (r fakeScopeReader) FinalizationSealScopeFacts(context.Context, *sql.Tx) (session.AgentFinalizationScopeFacts, error) {
	r.f.sealFactsCalls++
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
	hasExecution      bool
	finalizeErr       error
	finalizeRuns      int
	hasExecutionCalls int
}

func (f *fakeTurn) HasExecution() bool {
	f.hasExecutionCalls++
	return f.hasExecution
}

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
	if record.questionsCalls != 1 || record.snapshotCalls != 1 || record.beginTxCount != 1 ||
		scope.scopeFactsCalls != 1 || scope.sealFactsCalls != 1 {
		t.Fatalf("successful-read port calls = (q %d, snap %d, tx %d, scope %d, seal %d), want (1, 1, 1, 1, 1)",
			record.questionsCalls, record.snapshotCalls, record.beginTxCount, scope.scopeFactsCalls, scope.sealFactsCalls)
	}
	// The empty identity is refused without touching the ports.
	if _, err := component.ReadFacts(context.Background(), session.AgentFinalizationIdentity{}); !errors.Is(err, gate.ErrFinalizationFactsUnavailable) {
		t.Fatalf("empty identity must be refused: %v", err)
	}
	if record.questionsCalls != 1 || record.snapshotCalls != 1 || record.beginTxCount != 1 ||
		scope.scopeFactsCalls != 1 || scope.sealFactsCalls != 1 {
		t.Fatalf("empty identity must not touch any port: (q %d, snap %d, tx %d, scope %d, seal %d)",
			record.questionsCalls, record.snapshotCalls, record.beginTxCount, scope.scopeFactsCalls, scope.sealFactsCalls)
	}
	// Incomplete scope facts fail closed.
	scope.complete = false
	if _, err := component.ReadFacts(context.Background(), identity); !errors.Is(err, gate.ErrFinalizationFactsUnavailable) {
		t.Fatalf("incomplete facts must fail closed: %v", err)
	}
	if record.questionsCalls != 2 || record.snapshotCalls != 2 || record.beginTxCount != 2 ||
		scope.scopeFactsCalls != 2 || scope.sealFactsCalls != 2 {
		t.Fatalf("incomplete-read port calls = (q %d, snap %d, tx %d, scope %d, seal %d), want (2, 2, 2, 2, 2)",
			record.questionsCalls, record.snapshotCalls, record.beginTxCount, scope.scopeFactsCalls, scope.sealFactsCalls)
	}
	scope.complete = true
	// The pending-question error is wrapped, not swallowed.
	record.questionsErr = errors.New("notice read failed")
	if _, err := component.ReadFacts(context.Background(), identity); !errors.Is(err, record.questionsErr) {
		t.Fatalf("question read error must surface: %v", err)
	}
	if record.questionsCalls != 3 || record.snapshotCalls != 2 || record.beginTxCount != 2 {
		t.Fatalf("question-error path = (q %d, snap %d, tx %d), want (3, 2, 2)",
			record.questionsCalls, record.snapshotCalls, record.beginTxCount)
	}
	record.questionsErr = nil
	// The durable snapshot error is wrapped, not swallowed.
	record.snapshotErr = errors.New("row gone")
	if _, err := component.ReadFacts(context.Background(), identity); !errors.Is(err, record.snapshotErr) {
		t.Fatalf("snapshot error must surface: %v", err)
	}
	if record.questionsCalls != 4 || record.snapshotCalls != 3 || record.beginTxCount != 2 {
		t.Fatalf("snapshot-error path = (q %d, snap %d, tx %d), want (4, 3, 2)",
			record.questionsCalls, record.snapshotCalls, record.beginTxCount)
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
	if record.snapshotCalls != 0 || record.questionsCalls != 0 || record.beginTxCount != 0 {
		t.Fatalf("retire must not read facts or open transactions: %+v", record)
	}
}

// TestFinalizationComponentNewExecutionOwnsAndInherits pins the per-call
// execution construction over a real bound authority: only the call owning
// the matching session authority gets one, and the scope port binds once.
// Revert: remove the own-session authority search -> nil execution fails.
func TestFinalizationComponentNewExecutionOwnsAndInherits(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	scope := &fakeScopeFacts{complete: true}
	component, err := NewFinalizationComponent(FinalizationComponentDeps{
		Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn),
		ScopeFacts: scope,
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
	if scope.scopeFactsCalls != 1 || len(scope.builtFor) != 1 || scope.builtFor[0] != fixture.identity.SessionID {
		t.Fatalf("scope port calls = (%d, %v), want one binding to the owner", scope.scopeFactsCalls, scope.builtFor)
	}
	// A call with no finalization requirement stays inert.
	if exec, err := component.NewExecution(agentcall.SessionAgentCall{SessionID: fixture.identity.SessionID, LogicalCallID: fixture.identity.LogicalCallID}); err != nil || exec != nil {
		t.Fatalf("a call without a requirement must stay inert: (%v, %v)", exec, err)
	}
	// A descendant inheriting a foreign authority stays inert.
	if exec, err := component.NewExecution(agentcall.SessionAgentCall{SessionID: "child", LogicalCallID: "child-call", FinalizationAuthorities: fixture.snapshot}); err != nil || exec != nil {
		t.Fatalf("a foreign-authority descendant must stay inert: (%v, %v)", exec, err)
	}
	if scope.scopeFactsCalls != 1 {
		t.Fatalf("inert calls must not rebind the scope port: %d", scope.scopeFactsCalls)
	}
}

// TestFinalizationComponentStartExecutionRegistersAndRefusedBindLeavesRegistry
// pins the driver start: the execution installs and registers; a refused
// bind propagates and leaves the registry empty.
// Revert: drop c.cancel.Register -> CancelSession no longer cancels the
// gate; drop the BindScope call -> the refusal no longer propagates.
func TestFinalizationComponentStartExecutionRegistersAndRefusedBindLeavesRegistry(t *testing.T) {
	fixture, messages := newComponentFixture(t)
	scope := &fakeScopeFacts{complete: true}
	component, err := NewFinalizationComponent(FinalizationComponentDeps{
		Conn: fixture.conn, Messages: messages, NoticeStore: sessionfacade.NewSessionNoticeStore(fixture.conn),
		BindScope:  func(context.Context, agentcall.SessionAgentCall) error { return nil },
		Record:     &fakeRecordPort{beginTxFn: func(ctx context.Context) (*sql.Tx, error) { return fixture.conn.BeginTx(ctx, nil) }},
		ScopeFacts: scope,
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
	// One scope binding; the refused bind below must not bind again.
	if scope.scopeFactsCalls != 1 || scope.builtFor[0] != fixture.identity.SessionID {
		t.Fatalf("scope port binding = (%d, %v), want one bind to the owner", scope.scopeFactsCalls, scope.builtFor)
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
	if scope.scopeFactsCalls != 1 {
		t.Fatalf("a refused bind must not reach the scope port: %d", scope.scopeFactsCalls)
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
	if legacy.hasExecutionCalls != 1 {
		t.Fatalf("the guard must query HasExecution exactly once: %d", legacy.hasExecutionCalls)
	}
	failing := &fakeTurn{hasExecution: true, finalizeErr: errors.New("seal failed")}
	if err := component.FinalizeTurn(context.Background(), failing); !errors.Is(err, failing.finalizeErr) {
		t.Fatalf("the finalize outcome must propagate: %v", err)
	}
	if failing.finalizeRuns != 1 {
		t.Fatalf("an execution-carrying turn must finalize exactly once: %d", failing.finalizeRuns)
	}
	if failing.hasExecutionCalls != 1 {
		t.Fatalf("the guard must query HasExecution exactly once: %d", failing.hasExecutionCalls)
	}
	nilGuardTurn := &fakeTurn{hasExecution: true}
	if err := component.FinalizeTurn(context.Background(), nil); err != nil {
		t.Fatalf("nil turn: %v", err)
	}
	var nilComponent *FinalizationComponent
	if err := nilComponent.FinalizeTurn(context.Background(), nilGuardTurn); err != nil {
		t.Fatalf("nil component: %v", err)
	}
	if nilGuardTurn.hasExecutionCalls != 0 {
		t.Fatalf("nil turn/component must not query HasExecution: %d", nilGuardTurn.hasExecutionCalls)
	}
}

// TestFinalizationInertComponentStartsNoExecution pins the inert assembly:
// StartExecution hands back the context and a release, no bind hook call.
// Revert: drop the c.bindScope == nil guard in StartExecution -> panic.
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
