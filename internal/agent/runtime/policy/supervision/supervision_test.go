// Unit tests for the supervision registry's arming, progress-reset, live
// tick (HandleDeadline), callback admission, and driver-release decisions
// against fake Ports hosts (no DB, no store, no timer service -- the fakes
// record every armed deadline and every driver release). Only
// deterministic seams are covered; the full coordinator wiring lives in
// internal/agent's supervision_test.go fixtures.

package supervision

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/session"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionnotice"
	"github.com/stretchr/testify/require"
)

// fakeHost is a minimal Ports: everything unused is nil so a production
// change that starts depending on it fails loudly instead of silently, and
// only the deadline arming/firing seam records anything.
type fakeHost struct {
	mu        sync.Mutex
	delegates map[string]bool            // session IDs LookupDriver reports as delegated children
	drivers   map[string]toolwrap.Driver // registered delegation drivers (generation-carrying)

	facts  agentcall.BatchCutoverFacts
	probe  func() // invoked from BatchCutoverFacts when non-nil (see method below)
	agent  agentcall.SessionAgent
	svc    coresession.Service
	resume bool // AutoResumeSuspended

	armedCount  int
	armedAt     time.Time
	armedCookie time.Duration // interval the deadline was armed for
	firedGen    []uint64

	released    []string
	releasedGen []uint64
}

func (f *fakeHost) ConfigStore() *config.ConfigStore { return nil }

func (f *fakeHost) LookupDriver(sessionID string) (toolwrap.Driver, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.drivers[sessionID]; ok {
		return d, true
	}
	if f.delegates[sessionID] {
		return toolwrap.Driver{}, true
	}
	return toolwrap.Driver{}, false
}

func (f *fakeHost) ArmSupervisionDeadline(deadline time.Time, fn func()) {
	f.mu.Lock()
	f.armedCount++
	f.armedCookie = time.Until(deadline)
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (f *fakeHost) HandleSupervisionDeadline(sessionID string, generation uint64) {
	f.mu.Lock()
	f.firedGen = append(f.firedGen, generation)
	f.mu.Unlock()
}

func (f *fakeHost) BatchCutoverFacts() agentcall.BatchCutoverFacts {
	// probe fires every time the supervision path actually reaches the host
	// liveness read (HandleDeadline's WorkOpen probe); nil means the fake
	// behaves exactly as before. Guarded by the fake's own mutex so a probe
	// mutating host fields stays lock-safe.
	if f.probe != nil {
		f.mu.Lock()
		p := f.probe
		f.mu.Unlock()
		p()
	}
	return f.facts
}
func (f *fakeHost) AgentFor(string) agentcall.SessionAgent { return f.agent }
func (f *fakeHost) SessionNoticeStore() *session.SessionNoticeStore {
	return nil
}
func (f *fakeHost) SessionService() coresession.Service { return f.svc }
func (f *fakeHost) AutoResumeSuspended(string) bool     { return f.resume }
func (f *fakeHost) ReleaseDriverGeneration(sessionID string, generation uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, sessionID)
	f.releasedGen = append(f.releasedGen, generation)
}

// supervisedCtx carries a CallOptions interval override so the test never
// touches the process-wide default (intervalOverrideNS): a parallel test
// flipping SwapDefaultIntervalForTest cannot change these expectations.
func supervisedCtx(interval time.Duration) context.Context {
	return agentcall.WithCallOptions(context.Background(), &agentcall.CallOptions{
		SupervisionInterval: interval,
	})
}

// TestNoteWorkStartedArmsDeadline covers the arming path: a fresh root gets
// a state with the CallOptions interval and generation 1, a delegated child
// is never armed (design doc §7: only the root is supervised), and a
// supervision-disabled run is never armed either. The arming callback is
// invoked synchronously with the armed generation.
func TestNoteWorkStartedArmsDeadline(t *testing.T) {
	const (
		root  = "root-session"
		child = "delegated-child"
	)

	t.Run("fresh root is armed", func(t *testing.T) {
		reg := NewRegistry()
		host := &fakeHost{}

		reg.NoteWorkStarted(supervisedCtx(time.Minute), root, host)

		st, ok := reg.StateForTest(root)
		require.True(t, ok, "NoteWorkStarted must register the root")
		require.Equal(t, time.Minute, st.Interval, "the CallOptions interval override must be adopted")
		require.Equal(t, uint64(1), st.Generation, "the first arming is generation 1")
		require.Zero(t, st.TickCount)
		require.False(t, st.Paused)
		require.Equal(t, 1, host.armedCount, "exactly one deadline is armed")
		require.InDelta(t, float64(time.Minute), float64(host.armedCookie), float64(time.Second), "armed for ~the CallOptions interval (time.Until is slightly shorter)")
		require.Equal(t, []uint64{1}, host.firedGen, "the armed callback fires with the new generation")

		// A second job starting mid-countdown must not re-arm or bump the
		// generation (supervision.go's default branch).
		reg.NoteWorkStarted(supervisedCtx(time.Minute), root, host)
		st2, ok := reg.StateForTest(root)
		require.True(t, ok)
		require.Equal(t, st.Generation, st2.Generation, "an already-counting root keeps its generation")
		require.Equal(t, 1, host.armedCount, "no second deadline for a counting root")
	})

	t.Run("delegated child is never armed", func(t *testing.T) {
		reg := NewRegistry()
		host := &fakeHost{delegates: map[string]bool{child: true}}

		reg.NoteWorkStarted(supervisedCtx(time.Minute), child, host)

		_, ok := reg.StateForTest(child)
		require.False(t, ok, "a delegated child must not get supervision state")
		require.Zero(t, host.armedCount)
	})

	t.Run("disabled supervision is never armed", func(t *testing.T) {
		reg := NewRegistry()
		host := &fakeHost{}
		ctx := agentcall.WithCallOptions(context.Background(), &agentcall.CallOptions{
			SupervisionDisabled: true,
		})

		reg.NoteWorkStarted(ctx, root, host)

		_, ok := reg.StateForTest(root)
		require.False(t, ok)
		require.Zero(t, host.armedCount)
	})
}

// TestRecordProgressResetsBackoffAndAdvancesGeneration covers the
// completion path: a seeded mid-backoff state (grown interval, no-progress
// ticks counted, paused) collapses back to its base interval with cleared
// counters and a new generation, and a fresh deadline is armed.
func TestRecordProgressResetsBackoffAndAdvancesGeneration(t *testing.T) {
	const root = "root-session"

	reg := NewRegistry()
	host := &fakeHost{}
	base := DefaultConfig()
	base.Interval = time.Minute
	// Seed the registry's test-only generation counter so the production
	// RecordProgress bump lands on a known value (7 -> 8), not a coincidental
	// first generation.
	reg.SetNextGenerationForTest(7)
	reg.SeedStateForTest(root, func(sv *StateView) {
		sv.Config = base
		sv.Interval = 20 * time.Minute // grown by prior no-progress ticks
		sv.TickCount = 3
		sv.Generation = 7
		sv.Paused = true
	})

	before, ok := reg.StateForTest(root)
	require.True(t, ok)
	require.True(t, before.Paused, "precondition: the seeded state is paused mid-backoff")

	reg.RecordProgress(root, host)

	st, ok := reg.StateForTest(root)
	require.True(t, ok, "progress keeps the state alive")
	require.Equal(t, base.Interval, st.Interval, "the grown interval resets to the base interval")
	require.Zero(t, st.TickCount, "consecutive no-progress ticks reset")
	require.False(t, st.Paused, "a paused session resumes on progress")
	require.Equal(t, before.Generation+1, st.Generation, "progress advances the generation so the armed fire is new")
	require.Equal(t, uint64(8), st.Generation, "the counter was seeded to 7, so production RecordProgress assigns 8")
	require.Equal(t, 1, host.armedCount, "exactly one fresh deadline is armed")
	require.InDelta(t, float64(base.Interval), float64(host.armedCookie), float64(time.Second), "the fresh deadline is armed for ~the base interval (time.Until is slightly shorter)")
	require.Equal(t, []uint64{st.Generation}, host.firedGen, "the armed callback fires with the new generation")

	// Progress for an unknown session is a no-op (nothing armed, nothing registered).
	reg.RecordProgress("unknown-root", host)
	_, ok = reg.StateForTest("unknown-root")
	require.False(t, ok, "progress must not create state for an unknown session")
	require.Equal(t, 1, host.armedCount, "no deadline is armed for an unknown session")
}

// fakeFacts is a minimal BatchCutoverFacts: the huge interface is embedded
// so only the methods the supervision path actually calls need overriding
// (LiveWorkSummary for WorkOpen; LiveNodes/LiveDelegationNodes/
// LiveHeldQuestions for BuildSummaryAt; LiveDelegationChildOf for the
// release tail). The node-list signatures use session.BatchLiveNode (the
// session package alias of sessionbatchread.BatchLiveNode) so the fake
// satisfies agentcall.BatchCutoverFacts exactly as the interface declares it. Any production change that starts calling another method
// on the nil embedded value panics loudly instead of silently passing.
type fakeFacts struct {
	agentcall.BatchCutoverFacts

	liveWorkOwn, liveWorkDescendants int
	liveWorkErr                      error

	liveDelegationChildOf bool
}

func (f *fakeFacts) LiveWorkSummary(context.Context, string) (int, int, error) {
	return f.liveWorkOwn, f.liveWorkDescendants, f.liveWorkErr
}

func (f *fakeFacts) LiveNodes(context.Context, string) ([]session.BatchLiveNode, error) {
	return nil, nil
}

func (f *fakeFacts) LiveDelegationNodes(context.Context, string) ([]session.BatchLiveNode, error) {
	return nil, nil
}

func (f *fakeFacts) LiveHeldQuestions(context.Context, string) ([]sessionnotice.PendingNoticeDebt, error) {
	return nil, nil
}

func (f *fakeFacts) LiveDelegationChildOf(context.Context, string, string) (bool, error) {
	return f.liveDelegationChildOf, nil
}

// fakeAgent is a minimal SessionAgent: only IsSessionBusy is ever called by
// HandleDeadline / ReleaseChildDriverIfScopeClosed.
type fakeAgent struct {
	agentcall.SessionAgent
	busy bool
}

func (f *fakeAgent) IsSessionBusy(string) bool { return f.busy }

// fakeSessions is a minimal coresession.Service: only Get is called by the
// release tail (it needs the child's ParentSessionID).
type fakeSessions struct {
	coresession.Service
	rows map[string]coresession.Session
}

func (f *fakeSessions) Get(_ context.Context, id string) (coresession.Session, error) {
	if s, ok := f.rows[id]; ok {
		return s, nil
	}
	return coresession.Session{}, errors.New("session not found")
}

// deadlineHost builds a fakeHost wired for HandleDeadline: open-work facts,
// a (possibly busy) agent, and no notice store so the tick never opens the
// DB or persists an async notice -- the next arm happens before the
// nil-store return.
func deadlineHost(open bool, agent agentcall.SessionAgent) *fakeHost {
	facts := &fakeFacts{}
	if open {
		facts.liveWorkOwn = 1
	}
	return &fakeHost{facts: facts, agent: agent}
}

// idleRoot seeds a non-paused root state with a base one-minute interval at
// generation gen (and the registry counter at gen so a bump is genuinely new).
func idleRoot(t *testing.T, reg *Registry, root string, gen uint64) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Interval = time.Minute
	reg.SetNextGenerationForTest(gen)
	reg.SeedStateForTest(root, func(sv *StateView) {
		sv.Config = cfg
		sv.Interval = cfg.Interval
		sv.Generation = gen
	})
}

// TestHandleDeadline_Decisions pins HandleDeadline's gates: a scope with no
// open work drops the state without ticking, a busy agent leaves everything
// untouched, a missing agent is a no-op, and a real idle tick increments the
// tick count, grows the interval with the watchdog backoff, advances the
// generation and arms the next deadline/callback (before the nil
// notice-store early return -- no DB, no persisted async notice).
func TestHandleDeadline_Decisions(t *testing.T) {
	const root = "tick-root"
	wake := func(context.Context, string, bool) error { return nil }

	t.Run("no open work drops the state without ticking", func(t *testing.T) {
		reg := NewRegistry()
		host := deadlineHost(false, &fakeAgent{})
		idleRoot(t, reg, root, 1)

		reg.HandleDeadline(root, 1, host, wake)

		_, ok := reg.StateForTest(root)
		require.False(t, ok, "a scope with no open work must drop its supervision state")
		require.Zero(t, host.armedCount, "no tick, so no next deadline is armed")
		require.Empty(t, host.firedGen, "the tick must not re-fire itself")
	})

	t.Run("busy agent leaves state, generation and tick count unchanged", func(t *testing.T) {
		reg := NewRegistry()
		host := deadlineHost(true, &fakeAgent{busy: true})
		idleRoot(t, reg, root, 1)

		reg.HandleDeadline(root, 1, host, wake)

		st, ok := reg.StateForTest(root)
		require.True(t, ok, "a busy agent keeps its state")
		require.Zero(t, st.TickCount, "a skipped fire is not a no-progress tick")
		require.Equal(t, uint64(1), st.Generation, "the generation is untouched")
		require.Zero(t, host.armedCount, "no reschedule from a skipped fire")
	})

	t.Run("open work but nil agent is a no-op", func(t *testing.T) {
		reg := NewRegistry()
		host := deadlineHost(true, nil)
		idleRoot(t, reg, root, 1)

		reg.HandleDeadline(root, 1, host, wake)

		st, ok := reg.StateForTest(root)
		require.True(t, ok)
		require.Zero(t, st.TickCount)
		require.Equal(t, uint64(1), st.Generation)
		require.Zero(t, host.armedCount)
	})

	t.Run("normal open-work idle tick", func(t *testing.T) {
		reg := NewRegistry()
		host := deadlineHost(true, &fakeAgent{})
		idleRoot(t, reg, root, 1)

		reg.HandleDeadline(root, 1, host, wake)

		st, ok := reg.StateForTest(root)
		require.True(t, ok, "open work keeps the state alive through a tick")
		require.Equal(t, 1, st.TickCount, "the idle tick counts as one no-progress tick")
		require.Equal(t, 2*time.Minute, st.Interval, "the interval grows with the watchdog backoff (1m -> 2m)")
		require.Equal(t, uint64(2), st.Generation, "the tick advances the generation")
		require.Equal(t, 1, host.armedCount, "the next deadline is armed before the nil notice-store return")
		require.Equal(t, []uint64{2}, host.firedGen, "the armed callback fires with the new generation")
		require.InDelta(t, float64(2*time.Minute), float64(host.armedCookie), float64(time.Second),
			"armed for ~the grown interval (time.Until is slightly shorter)")
	})
}

// TestHandleDeadline_GenerationGates pins BOTH generation-admission gates of
// HandleDeadline: (1) the first stale check at the top of the tick
// (`stale := !ok || st.generation != generation || st.paused`, before the
// WorkOpen host probe) and (2) the second `st.generation != generation`
// re-check under the registry lock after the probe. The subtests are
// deliberately isolated per guard:
//
//   - "stale generation fire is a full no-op" pins guard (1): a fire carrying
//     an older generation must be rejected BEFORE the host probe -- the fake
//     host counts every BatchCutoverFacts (WorkOpen) probe, so this subtest
//     fails under a temporary revert that removes ONLY the first
//     comparison: the stale fire reaches the probe.
//   - "generation bumped during the probe is rejected under lock" pins guard
//     (2): the state's generation changes DURING the WorkOpen probe (the
//     probe re-seeds the state at a newer generation via the registry's
//     lock-safe test seam), so only the second under-lock comparison can
//     reject the fire -- this subtest fails under a temporary revert that
//     removes ONLY the second comparison: the tick proceeds (tick count,
//     interval, generation advance, rearm, armed callback) on a fire whose
//     generation no longer matches the live state.
//   - the other two subtests pin the remaining stale clauses (`!ok` and
//     `paused`) and the matching-generation control path.
//
// These assertions never rely on panic behavior: every rejection path is
// checked through observable host/state effects only.
func TestHandleDeadline_GenerationGates(t *testing.T) {
	const root = "gen-gate-root"
	wake := func(context.Context, string, bool) error { return nil }

	t.Run("stale generation fire is a full no-op before the host probe", func(t *testing.T) {
		reg := NewRegistry()
		host := deadlineHost(true, &fakeAgent{})
		var probes int
		host.probe = func() { host.mu.Lock(); probes++; host.mu.Unlock() }
		// State sits at generation 2 (counter seeded to 2); the deadline
		// fires for the older generation 1, as a pre-bump heap entry would.
		idleRoot(t, reg, root, 2)

		reg.HandleDeadline(root, 1, host, wake)

		st, ok := reg.StateForTest(root)
		require.True(t, ok, "a stale fire must not drop or replace the state")
		require.Equal(t, uint64(2), st.Generation, "the state's generation is untouched")
		require.Zero(t, st.TickCount, "a stale fire is not a no-progress tick")
		require.Equal(t, time.Minute, st.Interval, "no backoff growth from a stale fire")
		require.Zero(t, host.armedCount, "a stale fire must not arm a next deadline")
		require.Empty(t, host.firedGen, "no armed callback fires for a stale generation")
		require.Zero(t, probes, "the FIRST stale check must reject before any WorkOpen host probe "+
			"(this fails if only the first st.generation != generation comparison is removed)")
	})

	t.Run("generation bumped during the probe is rejected under lock", func(t *testing.T) {
		reg := NewRegistry()
		host := deadlineHost(true, &fakeAgent{})
		idleRoot(t, reg, root, 1)
		// The host probe (WorkOpen liveness read) moves the state's
		// generation forward DURING HandleDeadline, exactly as a concurrent
		// RecordProgress/NoteWorkStarted would: the re-seed is lock-safe
		// (the registry's own mutex) and replaces the state with a newer
		// generation, so only the SECOND under-lock comparison can still
		// reject this fire.
		host.probe = func() {
			reg.SetNextGenerationForTest(9)
			reg.SeedStateForTest(root, func(sv *StateView) {
				sv.Config = DefaultConfig()
				sv.Interval = time.Minute
				sv.Generation = 9
			})
		}

		reg.HandleDeadline(root, 1, host, wake)

		st, ok := reg.StateForTest(root)
		require.True(t, ok, "the bumped state is kept")
		require.Equal(t, uint64(9), st.Generation, "the bumped generation is untouched by the stale fire")
		require.Zero(t, st.TickCount, "the SECOND under-lock stale check must reject before the tick "+
			"(this fails if only the second st.generation != generation comparison is removed)")
		require.Equal(t, time.Minute, st.Interval, "no backoff growth from a fire whose generation no longer matches")
		require.Zero(t, host.armedCount, "no next deadline is armed for a fire the second check rejects")
		require.Empty(t, host.firedGen, "no armed callback fires for a fire the second check rejects")
	})

	t.Run("fire for a released (removed) entry is a no-op", func(t *testing.T) {
		reg := NewRegistry()
		host := deadlineHost(true, &fakeAgent{})
		idleRoot(t, reg, root, 1)
		// The scope closed and the state was removed; the previously armed
		// deadline still fires for its (now dangling) generation.
		reg.ClearIfPresent(root)

		reg.HandleDeadline(root, 1, host, wake)

		_, ok := reg.StateForTest(root)
		require.False(t, ok, "a fire must not resurrect a removed state")
		require.Zero(t, host.armedCount, "no next deadline is armed for a removed entry")
		require.Empty(t, host.firedGen, "no callback fires for a removed entry")
	})

	t.Run("matching generation control ticks and re-arms once", func(t *testing.T) {
		reg := NewRegistry()
		host := deadlineHost(true, &fakeAgent{})
		idleRoot(t, reg, root, 1)

		reg.HandleDeadline(root, 1, host, wake)

		st, ok := reg.StateForTest(root)
		require.True(t, ok, "the matching fire keeps the state alive")
		require.Equal(t, 1, st.TickCount, "the legitimate fire counts as one no-progress tick")
		require.Equal(t, 2*time.Minute, st.Interval, "the interval grows with the watchdog backoff (1m -> 2m)")
		require.Equal(t, uint64(2), st.Generation, "the tick advances the generation")
		require.Equal(t, 1, host.armedCount, "exactly one next deadline is armed")
		require.Equal(t, []uint64{2}, host.firedGen, "the armed callback fires once with the new generation")
	})
}

// TestAdmitCallback_Decisions pins callback admission: it succeeds while the
// callback state is open (one WaitGroup delta, lazily created shared
// context; the delta is balanced with Done so the Wait returns) and is
// rejected once the state is already closing (the stale/closed admission
// case: no Add, no context, ok=false).
func TestAdmitCallback_Decisions(t *testing.T) {
	newState := func(closing bool) CallbackState {
		mu := &sync.Mutex{}
		closingFlag := closing
		var ctx context.Context
		var cancel context.CancelFunc
		return CallbackState{Mu: mu, Closing: &closingFlag, Ctx: &ctx, Cancel: &cancel}
	}

	t.Run("admission succeeds with open callback state", func(t *testing.T) {
		reg := NewRegistry()
		cb := newState(false)
		var wg sync.WaitGroup
		ctx, ok := reg.AdmitCallback(&wg, cb)

		require.True(t, ok, "an open callback state admits the callback")
		require.NotNil(t, ctx, "admission returns the shared callback context")
		require.NotNil(t, cb.EnsureContext(), "the shared callback context is lazily created")
		waited := make(chan struct{})
		go func() {
			wg.Wait()
			close(waited)
		}()
		wg.Done() // balance the admitted Add(1) so the Wait above returns
		select {
		case <-waited:
		case <-time.After(5 * time.Second):
			t.Fatal("the admitted Add(1) was never balanced by the caller's Done")
		}
	})

	t.Run("reject when callback state is already closing", func(t *testing.T) {
		reg := NewRegistry()
		cb := newState(true)
		var wg sync.WaitGroup

		ctx, ok := reg.AdmitCallback(&wg, cb)

		require.False(t, ok, "a closing callback state rejects (stale) admission")
		require.Nil(t, ctx)
		wgDone := make(chan struct{})
		go func() {
			wg.Wait()
			close(wgDone)
		}()
		select {
		case <-wgDone:
		case <-time.After(5 * time.Second):
			t.Fatal("a rejected admission must not Add to the WaitGroup")
		}
	})
}

// releaseHost builds a fakeHost wired for ReleaseChildDriverIfScopeClosed:
// a registered driver generation, a non-busy (or absent) agent, a resolvable
// session row, and configurable delegation liveness.
func releaseHost(t *testing.T, liveDelegation bool, child, parent string, resume bool) (*fakeHost, *fakeFacts) {
	t.Helper()
	facts := &fakeFacts{liveDelegationChildOf: liveDelegation}
	svc := &fakeSessions{rows: map[string]coresession.Session{
		child: {ID: child, ParentSessionID: parent},
	}}
	return &fakeHost{
		facts:   facts,
		agent:   &fakeAgent{busy: false},
		svc:     svc,
		resume:  resume,
		drivers: map[string]toolwrap.Driver{child: {Generation: 42}},
	}, facts
}

// TestReleaseChildDriverIfScopeClosed_Decisions pins the driver-lifecycle
// release tail: it releases EXACTLY the observed driver generation when the
// child's scope is closed, keeps the record while the delegation is live and
// no suspend-resume fact says otherwise, and keeps it for a busy (mid-turn)
// child even when the delegation row already says closed -- the IsSessionBusy
// guard fires before the liveness read.
func TestReleaseChildDriverIfScopeClosed_Decisions(t *testing.T) {
	const (
		child  = "child-session"
		parent = "parent-session"
	)

	t.Run("closed delegation releases the observed generation", func(t *testing.T) {
		reg := NewRegistry()
		host, _ := releaseHost(t, false, child, parent, false)

		reg.ReleaseChildDriverIfScopeClosed(context.Background(), child, host)

		require.Equal(t, []string{child}, host.released, "the driver record is released")
		require.Equal(t, []uint64{42}, host.releasedGen, "exactly the observed registration generation is released")
	})

	t.Run("live delegation without auto-resume keeps the record", func(t *testing.T) {
		reg := NewRegistry()
		host, _ := releaseHost(t, true, child, parent, false)

		reg.ReleaseChildDriverIfScopeClosed(context.Background(), child, host)

		require.Empty(t, host.released, "a live delegation still drives the child: the record stays")
	})

	t.Run("live delegation with AutoResumeSuspended releases", func(t *testing.T) {
		reg := NewRegistry()
		host, _ := releaseHost(t, true, child, parent, true)

		reg.ReleaseChildDriverIfScopeClosed(context.Background(), child, host)

		require.Equal(t, []string{child}, host.released, "a stopped tree (AutoResumeSuspended) releases despite the live row")
		require.Equal(t, []uint64{42}, host.releasedGen)
	})

	t.Run("busy child keeps its record even with a closed scope", func(t *testing.T) {
		reg := NewRegistry()
		host, _ := releaseHost(t, false, child, parent, false)
		host.agent = &fakeAgent{busy: true}

		reg.ReleaseChildDriverIfScopeClosed(context.Background(), child, host)

		require.Empty(t, host.released, "a mid-turn child (busy mailbox) keeps its record: a live turn means the scope is not closing")
	})

	t.Run("live delegation with busy agent keeps the record too", func(t *testing.T) {
		reg := NewRegistry()
		host, _ := releaseHost(t, true, child, parent, false)
		host.agent = &fakeAgent{busy: true}

		reg.ReleaseChildDriverIfScopeClosed(context.Background(), child, host)

		require.Empty(t, host.released, "the busy guard short-circuits before the delegation-liveness read")
	})

	t.Run("unregistered session releases nothing", func(t *testing.T) {
		reg := NewRegistry()
		host, _ := releaseHost(t, false, child, parent, false)

		reg.ReleaseChildDriverIfScopeClosed(context.Background(), "other-session", host)

		require.Empty(t, host.released)
	})

	t.Run("root session (no parent) releases nothing", func(t *testing.T) {
		reg := NewRegistry()
		host, _ := releaseHost(t, false, child, parent, false)
		host.svc = &fakeSessions{rows: map[string]coresession.Session{
			child: {ID: child}, // ParentSessionID empty: a root
		}}

		reg.ReleaseChildDriverIfScopeClosed(context.Background(), child, host)

		require.Empty(t, host.released)
	})
}

// TestHandleDeadline_PausedEntryDoesNotTick pins the pause half of the stale
// predicate: an entry whose no-progress backoff is exhausted (paused) must not
// tick or arm again on a stray deadline; only RecordProgress resumes it.
func TestHandleDeadline_PausedEntryDoesNotTick(t *testing.T) {
	const root = "paused-root"
	wake := func(context.Context, string, bool) error { return nil }
	reg := NewRegistry()
	host := deadlineHost(true, &fakeAgent{})
	cfg := DefaultConfig()
	cfg.Interval = time.Minute
	reg.SetNextGenerationForTest(1)
	reg.SeedStateForTest(root, func(sv *StateView) {
		sv.Config = cfg
		sv.Interval = cfg.Interval
		sv.Generation = 1
		sv.TickCount = cfg.MaxNoProgress
		sv.Paused = true
	})

	reg.HandleDeadline(root, 1, host, wake)

	st, ok := reg.StateForTest(root)
	require.True(t, ok, "a paused entry is kept, not dropped")
	require.True(t, st.Paused, "only RecordProgress resumes a paused entry")
	require.Equal(t, cfg.MaxNoProgress, st.TickCount, "a stray deadline is not another no-progress tick")
	require.Equal(t, uint64(1), st.Generation, "the generation is untouched")
	require.Zero(t, host.armedCount, "a paused entry arms no next deadline")
	require.Empty(t, host.firedGen, "no callback fires for a paused entry")
}
