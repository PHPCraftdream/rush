package supervision

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/session"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
)

// Ports is the supervision registry's core host port: config resolution,
// deadline arming/firing, live-work facts, agent and store access, and the
// delegated-child driver lifecycle the release tail needs.
type Ports interface {
	ConfigStore() *config.ConfigStore
	LookupDriver(string) (toolwrap.Driver, bool)
	ArmSupervisionDeadline(time.Time, func())
	HandleSupervisionDeadline(string, uint64)
	BatchCutoverFacts() agentcall.BatchCutoverFacts
	AgentFor(string) agentcall.SessionAgent
	SessionNoticeStore() *session.SessionNoticeStore
	SessionService() coresession.Service
	AutoResumeSuspended(string) bool
	ReleaseDriverGeneration(string, uint64)
}

// ReleasePorts is the release-callback port: admission under the closing
// mutex, the release-time work hook, and the delegation re-check.
type ReleasePorts interface {
	AdmitCallback(*sync.WaitGroup) (context.Context, bool)
	AfterReleaseContext(context.Context, string)
	RunReleaseCallbackHook(context.Context)
	NoteSubAgentChildRunEnded(string)
}

// CallbackState is the coordinator's callback admission state, borrowed by
// pointer: the same mutex that closes admission guards the shared callback
// context.
type CallbackState struct {
	Mu      *sync.Mutex
	Closing *bool
	Ctx     *context.Context
	Cancel  *context.CancelFunc
}

// OnSessionIdleHook is wired as every SessionAgent's OnSessionIdle
// (coordinator_tools.go): the universal "the mailbox of this session was
// just released" trigger. Only admission runs on the releasing goroutine;
// bookkeeping and DB work run in the registered callback.
func (sr *Registry) OnSessionIdleHook(sessionID string, release ReleasePorts, wg *sync.WaitGroup) {
	ctx, ok := release.AdmitCallback(wg)
	if !ok {
		return
	}
	go func() {
		defer wg.Done()
		release.AfterReleaseContext(ctx, sessionID)
	}()
}

// AdmitCallback registers BEFORE spawn, under the same mutex that closes
// admission. No positive Add can race shutdown's Wait, including a natural
// ledger completion whose onWebDone invocation was delayed past ledger.close.
func (sr *Registry) AdmitCallback(wg *sync.WaitGroup, cbState CallbackState) (context.Context, bool) {
	cbState.Mu.Lock()
	defer cbState.Mu.Unlock()
	if *cbState.Closing {
		return nil, false
	}
	ctx := cbState.EnsureContext()
	wg.Add(1)
	return ctx, true
}

// EnsureContext lazily creates the shared callback context under the
// admission mutex (AdmitCallback's caller holds it; the coordinator's
// shutdown path calls it through the same CallbackState).
func (cbState CallbackState) EnsureContext() context.Context {
	if *cbState.Ctx == nil {
		*cbState.Ctx, *cbState.Cancel = context.WithCancel(context.Background())
	}
	return *cbState.Ctx
}

// AfterRelease is the release-time work: the phase-3 delegation re-check
// (NoteSubAgentChildRunEnded, which returns at once for a session that is
// not a delegated child) and doc sec.3.4 item 3 -- the debt check that
// submits a Drain if the session owes a reaction. Which launches are allowed
// is decided by wakeSession's ONE predicate (policy, then the launch gate the
// finished leg's accounting already wrote): a failed, refused or no-turn Drain
// does not relaunch itself here, and an unreadable debt check goes to the
// re-check set.
func (sr *Registry) AfterRelease(sessionID string, core Ports, release ReleasePorts, wg *sync.WaitGroup) {
	ctx, ok := release.AdmitCallback(wg)
	if !ok {
		return
	}
	defer wg.Done()
	release.AfterReleaseContext(ctx, sessionID)
}

func (sr *Registry) AfterReleaseContext(ctx context.Context, sessionID string, core Ports, release ReleasePorts, wake func(context.Context, string, bool) error) {
	release.RunReleaseCallbackHook(ctx)
	if sessionID == "" {
		return
	}
	// A delegated child's turn just ended (its first turn, a Drain turn, a
	// turn a Stop cut off). #1130: no parent charge — the child paid its own
	// cost_self as it ran, and readers sum the subtree on demand.
	release.NoteSubAgentChildRunEnded(sessionID)
	if err := wake(ctx, sessionID, false); err != nil {
		slog.Debug("onSessionIdle: release-triggered drain attempt did not complete", "session_id", sessionID, "err", err)
	}
	// The wake above routes through AgentFor, so it must run BEFORE the
	// driver record can be torn down. After it, close the record's lifecycle:
	// in the batch world nothing else ever unregisters a child's
	// delegated child driver (the ledger's recheckChild tail that used to call
	// releaseDriverIfScopeClosed is deleted), so AgentFor would route every
	// later wake/cancel to a stale task-agent forever, contradicting
	// coordinator_work_scope.go's "a delivered delegation is unregistered by
	// design".
	//
	// REVERT CHECK (batch port, repair round 11 item 3): making this call a
	// no-op leaves TestChildRunEnd_ReleaseChargesNothing red at "and its
	// driver is released" (coordinator_child_cost_test.go) -- the driver
	// record survives Kill + AfterRelease forever.
	sr.ReleaseChildDriverIfScopeClosed(ctx, sessionID, core)
}

// ReleaseChildDriverIfScopeClosed is AfterReleaseContext's driver-lifecycle
// tail: it removes sessionID's delegated driver record (and its allowlist
// entry) once the child's scope is closed. Conservative by construction:
//
//   - only a delegated child (a resolvable ParentSessionID) is considered;
//   - a session mid-turn (its driver's mailbox busy) keeps its record -- a
//     live turn means the scope is not closing (the BGShell wake contract:
//     TestBGShellDone_DelegatedChildIsWokenWhateverTheClaimSays);
//   - a delegation whose batch row still runs AND whose tree was not stopped
//     keeps its record: the delegation still drives the child;
//   - any unreadable read (session row, delegation row) keeps the record.
//
// A stopped tree is AutoResumeSuspended (stopTree suspends every member),
// which is the in-process fact that the operator closed the scope even while
// the durable stop request still pends on the executor (in fixtures there is
// no runner at all, so the row can never go terminal on its own). Releasing
// cannot strand debt: the debt stays in the DB, and decide()/drainPolicy
// re-derives every later launch through the policy (a released child's Drain
// is refused there, and a resume_session_id re-registers the driver via
// runSubAgent before its next turn).
func (sr *Registry) ReleaseChildDriverIfScopeClosed(ctx context.Context, sessionID string, host Ports) {
	if host.SessionService() == nil || sessionID == "" {
		return
	}
	observed, registered := host.LookupDriver(sessionID)
	if !registered {
		return
	}
	if ag := host.AgentFor(sessionID); ag != nil && ag.IsSessionBusy(sessionID) {
		return
	}
	sess, err := host.SessionService().Get(ctx, sessionID)
	if err != nil {
		return
	}
	if sess.ParentSessionID == "" {
		return
	}
	live, err := host.BatchCutoverFacts().LiveDelegationChildOf(ctx, sess.ParentSessionID, sessionID)
	if err != nil {
		return
	}
	if live && !host.AutoResumeSuspended(sessionID) {
		return
	}
	// Release exactly the registration the reads above were made about: a
	// resume that registered a newer driver meanwhile keeps its record.
	host.ReleaseDriverGeneration(sessionID, observed.Generation)
}

// StateView is SeedStateForTest/StateForTest's projection: only the fields
// the root coordinator fixtures' test seam needs, copied under the
// registry's own lock.
type StateView struct {
	Config     Config
	Interval   time.Duration
	TickCount  int
	Generation uint64
	Paused     bool
}

// SeedStateForTest installs (or overwrites) sessionID's supervision state
// under the registry's lock, applying fn to the fresh projection first.
// Test-only seam mirroring drainctl.Arbiter.SeedStateForTest: root-package
// fixtures cannot reach the registry's unexported state directly.
func (sr *Registry) SeedStateForTest(sessionID string, fn func(*StateView)) {
	if sr == nil || sessionID == "" {
		return
	}
	v := StateView{}
	if fn != nil {
		fn(&v)
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.byRoot[sessionID] = &state{
		rootSessionID: sessionID,
		cfg:           v.Config,
		interval:      v.Interval,
		tickCount:     v.TickCount,
		generation:    v.Generation,
		paused:        v.Paused,
	}
}

// StateForTest returns sessionID's state projection under the registry's
// lock. Test-only seam.
func (sr *Registry) StateForTest(sessionID string) (StateView, bool) {
	if sr == nil {
		return StateView{}, false
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	st, ok := sr.byRoot[sessionID]
	if !ok {
		return StateView{}, false
	}
	return StateView{
		Config:     st.cfg,
		Interval:   st.interval,
		TickCount:  st.tickCount,
		Generation: st.generation,
		Paused:     st.paused,
	}, true
}

// LenForTest returns the number of live supervision states under the
// registry's lock. Test-only seam.
func (sr *Registry) LenForTest() int {
	if sr == nil {
		return 0
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return len(sr.byRoot)
}

// SetNextGenerationForTest seeds the registry's generation counter.
// Test-only seam (fixtures need a known next generation so a later bump is
// genuinely new, not a coincidental collision).
func (sr *Registry) SetNextGenerationForTest(n uint64) {
	if sr == nil {
		return
	}
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.nextGen = n
}
