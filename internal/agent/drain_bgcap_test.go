// The web bg-shell auto-resume cap (R3B-6, R4B-1): maxConsecutiveAutoResumes
// slots per human message, spent once at admission (claimAutoResumeSlot) by the
// completion's own launch. A release or tick re-check compares the cap WITHOUT
// spending a slot and defers the debt only when none of its rows holds a slot,
// i.e. every row is a completion that arrived over the cap. A row whose slot
// was spent but whose launch was paced, refused, held or deferred is retried
// and closed at K=3 like any other debt.
package agent

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/shell/shellbg"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/stretchr/testify/require"
)

// finishedBackgroundShell runs a trivial real background shell owned by
// sessionID to completion.
func finishedBackgroundShell(t *testing.T, workDir, sessionID string) *shellbg.BackgroundShell {
	t.Helper()
	mgr := shellbg.NewBackgroundShellManager()
	sh, err := mgr.StartOwned(t.Context(), sessionID, workDir, nil, "echo done", "cap test")
	require.NoError(t, err)
	require.True(t, sh.WaitContext(t.Context()))
	return sh
}

// newBGShellCapFixture is a plain web root session (no delegation driver) with
// AutoResumeOnJobDone on and its real agent behind a Run counter. The test must
// not be parallel (the OAuth fixture isolates the global config paths).
func newBGShellCapFixture(t *testing.T, title string, opts attemptFixtureOpts) (*attemptFixture, *countingAgent) {
	t.Helper()
	opts.noIdle, opts.noDriver, opts.oauthProvider = true, true, oauthTestProvider
	f := newAttemptFixture(t, title, opts)
	f.rotateCredentials(oauthTestProvider)
	f.coord.cfg.Config().Options.AutoResumeOnJobDone = boolPtr(true)
	f.coord.SetPersistentMode(true)
	t.Cleanup(f.coord.StopRecheckTicker)
	runs := &countingAgent{SessionAgent: f.sa}
	f.coord.currentAgent = runs
	return f, runs
}

// complete delivers one real background-shell completion and waits for its
// detached wake to return.
func (f *attemptFixture) complete() {
	f.t.Helper()
	f.coord.notifyBackgroundJobDone(f.sessID, finishedBackgroundShell(f.t, f.env.workingDir, f.sessID))
	f.coord.waitRecheckWakes()
}

// expireDrainPause ends the session's launch pause without waiting for it.
func (f *attemptFixture) expireDrainPause() {
	f.coord.seedArbiterState(f.sessID, func(s *arbiterState) {
		s.gate.RetryAt = time.Now().Add(-time.Second)
	})
}

// maxNoticeAttempts is the highest wake_attempts among the visible debt rows.
func (f *attemptFixture) maxNoticeAttempts(ctx context.Context) int {
	f.t.Helper()
	store := session.NewBatchStore(f.env.conn)
	snap, err := store.BatchReactionCaptureDebtSnapshot(ctx, f.sessID)
	require.NoError(f.t, err)
	maxAttempts, err := store.BatchReactionMaxWakeAttempts(ctx, f.sessID, snap)
	require.NoError(f.t, err)
	return maxAttempts
}

func (f *attemptFixture) hasDebt(ctx context.Context) bool {
	f.t.Helper()
	debt, err := session.NewBatchStore(f.env.conn).BatchReactionDebtExists(ctx, f.sessID)
	require.NoError(f.t, err)
	return debt
}

// A13 (rewritten): six REAL completions through notifyBackgroundJobDone; the
// first five each spend a slot and launch a Drain that really reacts. The sixth
// arrives over the cap: it launches nothing, and neither the release/tick
// re-check nor a direct wake launches it either (its row is only an over-cap
// row); a human message re-arms.
//
// Revert-check: making the arbiter cap rule never defer (or dropping the cap
// comparison from drainPolicy) lets the re-check launch a sixth Drain and turns
// the run count red; refusing the fifth completion at the fact path (a "<" after
// the bump) leaves four Drains and turns the first assertion red.
func TestBGShellCap_ExactlyFiveAutoResumes(t *testing.T) {
	ctx := context.Background()
	f, runs := newBGShellCapFixture(t, "attempt-bgshell-cap", attemptFixtureOpts{})

	for range maxConsecutiveAutoResumes {
		f.complete()
	}
	require.Eventually(t, func() bool { return !f.hasDebt(ctx) && !f.sa.IsSessionBusy(f.sessID) }, 10*time.Second, 5*time.Millisecond)
	f.coord.waitRecheckWakes()
	require.EqualValues(t, maxConsecutiveAutoResumes, runs.runs.Load(), "one Drain per slot")

	f.complete() // the sixth: no slot
	require.EqualValues(t, maxConsecutiveAutoResumes, runs.runs.Load(), "the sixth completion launches nothing")
	require.True(t, f.hasDebt(ctx), "its notice stays debt (visible), deferred")
	require.EqualValues(t, 1, f.coord.bgShellOverCapCount(f.sessID))

	// The release of a Drain and the 60s pass re-check the sixth completion's
	// still-owed debt: only an over-cap row is left, so they must not launch.
	require.NoError(t, f.coord.wakeSession(ctx, f.sessID, false))
	f.pass(ctx)
	require.EqualValues(t, maxConsecutiveAutoResumes, runs.runs.Load(), "a re-check must not launch an over-cap row")
	v := f.coord.drainPermitted(ctx, f.sessID, false)
	require.Equal(t, drainDeferred, v.Kind)
	require.Contains(t, v.Reason, "cap reached")

	f.coord.ResetAutoResumeCounter(f.sessID)
	require.Zero(t, f.coord.bgShellOverCapCount(f.sessID), "a human message clears the over-cap ids too")
	require.NoError(t, f.coord.wakeSession(ctx, f.sessID, false))
	require.EqualValues(t, maxConsecutiveAutoResumes+1, runs.runs.Load(), "a human message re-arms auto-resume")
}

// R4B-1: a slot is spent at admission, before the launch decision, so a
// completion whose launch was paced still owns it. The first Drain fails (a
// counted, paced attempt); four more shells finish inside the pause and spend
// slots 2-5 without submitting anything. Once the pause is over ONE re-check
// must launch (the debt is all slot rows, none over the cap), and the rows are
// retried and closed at K=3 like any other debt: row 1 at its third attempt,
// rows 2-5 (which joined later) at theirs, one marker per close.
//
// Revert-check: deferring every bg-shell-only debt at the cap for a re-check
// (the arbiter cap rule returning the bgOnly answer alone) launches nothing at
// the tick and turns the run count red at the first pass.
func TestBGShellCap_SpentSlotsBehindAPauseAreRetriedAndClosed(t *testing.T) {
	ctx := context.Background()
	shrinkDrainRetry(t, time.Hour) // the pause ends only when the test says so
	f, runs := newBGShellCapFixture(t, "attempt-bgshell-cap-paused", attemptFixtureOpts{handler: emptyReplyResponse})

	f.complete() // slot 1: its Drain reaches the provider, nothing reacted
	require.EqualValues(t, 1, runs.runs.Load())
	require.EqualValues(t, 1, f.maxNoticeAttempts(ctx))
	require.Equal(t, drainPaced, f.coord.drainPermitted(ctx, f.sessID, false).Kind)

	for range maxConsecutiveAutoResumes - 1 {
		f.complete() // slots 2-5: the gate is paced, nothing is submitted
	}
	require.Equal(t, maxConsecutiveAutoResumes, f.coord.consecutiveResume(f.sessID), "every slot is spent")
	require.Zero(t, f.coord.bgShellOverCapCount(f.sessID))
	require.EqualValues(t, 1, runs.runs.Load(), "nothing was submitted inside the pause")

	f.expireDrainPause()
	f.pass(ctx)
	require.EqualValues(t, 2, runs.runs.Load(), "a re-check retries the rows whose slot was spent")
	require.EqualValues(t, 2, f.maxNoticeAttempts(ctx), "the first row's second attempt")

	f.expireDrainPause()
	f.pass(ctx)
	require.EqualValues(t, 3, runs.runs.Load())
	require.Equal(t, 1, f.markers(ctx), "the first row reached K=3 and was closed; the later rows keep their own clock")
	require.True(t, f.hasDebt(ctx))

	f.expireDrainPause()
	f.pass(ctx)
	require.EqualValues(t, 4, runs.runs.Load())
	require.Equal(t, 2, f.markers(ctx), "rows 2-5 reached K=3 and were closed")
	require.False(t, f.hasDebt(ctx), "nothing is left owed")
}

// the arbiter cap rule defers exactly when every slot is spent and the ENTIRE
// debt is bg-shell rows every one of which is an over-cap completion (its id is
// in the set).
//
// Revert-check: deferring when ANY row is over-cap (instead of every row) turns
// the "one row holds a slot" case red; dropping the bgOnly guard defers the
// mixed-debt case; deferring before the cap is reached turns the first case
// red; comparing sizes without the prune (the round-4 rule) turns the "gone
// over-cap row" case red.
func TestBGShellCapDeferred_OnlyWhenEveryDebtRowIsOverCap(t *testing.T) {
	cases := []struct {
		name         string
		slots        int
		rows         int
		overIdx      []int // indexes of the debt rows recorded as over-cap
		gone         int   // recorded over-cap ids whose rows are no longer in the debt
		jobDebt      bool
		wantDeferred bool
	}{
		{"cap not reached", maxConsecutiveAutoResumes - 1, 3, []int{0, 1, 2}, 0, false, false},
		{"every row is over the cap", maxConsecutiveAutoResumes, 3, []int{0, 1, 2}, 0, false, true},
		{"one row holds a slot", maxConsecutiveAutoResumes, 3, []int{1, 2}, 0, false, false},
		{"the OLD row holds a slot, newer ones are over the cap", maxConsecutiveAutoResumes, 2, []int{1}, 0, false, false},
		{"an over-cap row that left the debt hides no slot row", maxConsecutiveAutoResumes, 1, nil, 1, false, false},
		{"only slot rows", maxConsecutiveAutoResumes, 5, nil, 0, false, false},
		{"no debt at all", maxConsecutiveAutoResumes, 0, nil, 0, false, false},
		{"job debt alongside an over-cap row", maxConsecutiveAutoResumes, 1, []int{0}, 0, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, _ := newBGShellCapFixture(t, "cap-deferred", attemptFixtureOpts{noIdle: true})
			for range tc.slots {
				f.coord.bumpConsecutiveResume(f.sessID)
			}
			ids := make([]int64, 0, tc.rows)
			for range tc.rows {
				id, err := f.store.InsertSessionNoticeReturningID(ctx, f.sessID, session.NoticeKindBGShellDone, "done", true, "")
				require.NoError(t, err)
				ids = append(ids, id)
			}
			f.coord.seedArbiterState(f.sessID, func(s *arbiterState) {
				s.overCap = make(map[int64]struct{})
				for _, i := range tc.overIdx {
					s.overCap[ids[i]] = struct{}{}
				}
				for i := range tc.gone {
					s.overCap[int64(9000+i)] = struct{}{}
				}
			})
			if tc.jobDebt {
				f.seedDebt(ctx, "call-1", false)
			}

			deferred, err := capDeferred(ctx, f.coord, f.sessID)
			require.NoError(t, err)
			require.Equal(t, tc.wantDeferred, deferred)
		})
	}
}

// bindRealNodeFacts binds the REAL node-backed fact source over the attempt
// fixture's own database (the production wiring shape, app_agent_setup.go
// 202-209): every readTurnFactsBatch read below is a real batch_nodes /
// session_notices read, never the unknown fail-safe's unconditional error
// (jb-g1b.gh#6).
func bindRealNodeFacts(t *testing.T, f *attemptFixture) BatchCutoverFacts {
	t.Helper()
	return bindBatchNodeFacts(t, f.coord, f.env.conn, f.env.workingDir)
}

// seedOverCapCompletion inserts one bg-shell completion row and records its
// over-cap mark: the state a completion lands in when every slot is spent.
func (f *attemptFixture) seedOverCapCompletion(ctx context.Context, text string) {
	f.t.Helper()
	id, err := f.store.InsertSessionNoticeReturningID(ctx, f.sessID, session.NoticeKindBGShellDone, text, true, "")
	require.NoError(f.t, err)
	f.coord.seedArbiterState(f.sessID, func(s *arbiterState) {
		if s.overCap == nil {
			s.overCap = make(map[int64]struct{})
		}
		s.overCap[id] = struct{}{}
	})
}

// readObservingFacts decorates the real node facts with one hook: after the
// REAL pending-inclusive rows read returns, it captures the arbiter's
// over-cap state exactly as the check's gated observation saw it. Only
// PendingInclusiveDebt is reachable from the cap check's fact read
// (readTurnFactsBatch); the embedded interface keeps the wrapper honest
// about that scope.
type readObservingFacts struct {
	BatchCutoverFacts
	afterRead func()
}

func (r readObservingFacts) PendingInclusiveDebt(ctx context.Context, owner string) (session.BatchPendingDebt, error) {
	rows, err := r.BatchCutoverFacts.PendingInclusiveDebt(ctx, owner)
	r.afterRead()
	return rows, err
}

// TestBGShellCapDeferred_BlockedByAnArrivalInFlightFailsClosed: a REAL
// arrival parked mid-step (its notice row is committed, its over-cap mark is
// not — the bgArrivalInsertedSeam point) holds bgArrival. The check reaches
// the gate (readTurnFactsGateSeam fires immediately before the acquisition,
// readTurnFactsBatch:489-491) and parks there; cancelling it WHILE parked
// must surface the cancellation attributed to the ARRIVAL WAIT.
//
// Two schedules:
//   - gate present: the check parks at the held gate; the cancel unblocks
//     that wait; the error is "turn facts: bg arrival: context canceled" and
//     every assertion below passes.
//   - gate acquisition deleted (the mutation): the check never parks — it
//     proceeds straight to the rows read with the cancelled context, so the
//     error is "turn facts: batch debt rows: context canceled" or, if the
//     read won the race against the cancel, there is no error at all. Either
//     way the test is red: the "bg arrival" attribution fails when the
//     cancellation came from the read, and require.Error fails when the read
//     completed before the cancel.
func TestBGShellCapDeferred_BlockedByAnArrivalInFlightFailsClosed(t *testing.T) {
	f, _ := newBGShellCapFixture(t, "cap-gate", attemptFixtureOpts{noIdle: true})
	bindRealNodeFacts(t, f)
	ctx := context.Background()
	for range maxConsecutiveAutoResumes {
		f.coord.bumpConsecutiveResume(f.sessID)
	}
	f.seedOverCapCompletion(ctx, "over-cap completion #1")

	// Park one REAL arrival mid-step: row committed, slot decision pending.
	inserted := make(chan struct{})
	releaseInsert := make(chan struct{})
	park := func() {
		inserted <- struct{}{}
		<-releaseInsert
	}
	bgArrivalInsertedSeam.Store(&park)
	t.Cleanup(func() { bgArrivalInsertedSeam.Store(nil) })
	arrivalDone := make(chan bool, 1)
	go func() { arrivalDone <- f.coord.persistBGShellCompletion(f.sessID, "sh-gate", "done") }()
	<-inserted // the arrival holds the gate: row committed, mark pending

	// Park the check AT the gate, then cancel it while it waits there; the
	// parked arrival is released only after the check has returned.
	reached := make(chan struct{})
	atGate := func() { close(reached) }
	readTurnFactsGateSeam.Store(&atGate)
	t.Cleanup(func() { readTurnFactsGateSeam.Store(nil) })
	blocked, cancel := context.WithCancel(context.Background())
	type answer struct {
		deferred bool
		err      error
	}
	checkDone := make(chan answer, 1)
	go func() {
		d, err := capDeferred(blocked, f.coord, f.sessID)
		checkDone <- answer{d, err}
	}()
	<-reached // the check is at the gate; the gate being held, it parks there
	cancel()  // cancel WHILE parked; release nothing yet

	res := <-checkDone
	close(releaseInsert)
	<-arrivalDone

	require.Error(t, res.err, "a check cancelled while parked at the arrival gate must fail closed")
	require.ErrorIs(t, res.err, context.Canceled)
	require.Contains(t, res.err.Error(), "bg arrival",
		"the cancellation must be attributed to the arrival wait itself — this assertion is what proves the check parked at the gate")
	require.False(t, res.deferred)
}

// TestBGShellCapDeferred_ArrivalAndRowsAreOneConsistentPair: the debt-rows
// read and the over-cap set are ONE ordered observation (ASYNC-02/09). A REAL
// arrival is parked mid-step (its row is committed, its over-cap mark is not)
// and holds the gate; the check must queue behind it, so the pair it observes
// is consistent — both rows over-cap — and rule 11
// (turn_arbiter.go:311-314) defers. readObservingFacts captures the over-cap
// state at the moment of the check's OWN rows read, inside the gate, not
// after the fact.
//
// Two schedules:
//   - gate present: the check's rows read runs strictly after the arrival's
//     slot decision (the check can only take the gate after the arrival
//     released it, and the release happens after the decision), so
//     observedCount and the post-run count are both 2 and the launch defers.
//     Deterministic.
//   - gate acquisition deleted (the mutation): the check's rows read races
//     the parked arrival's slot decision, so THIS test's outcome is not
//     deterministic and may false-pass. The deterministic deletion detector
//     is TestBGShellCapDeferred_BlockedByAnArrivalInFlightFailsClosed above.
func TestBGShellCapDeferred_ArrivalAndRowsAreOneConsistentPair(t *testing.T) {
	f, _ := newBGShellCapFixture(t, "cap-pair", attemptFixtureOpts{noIdle: true})
	nodeFacts := bindRealNodeFacts(t, f)
	observedCount := 0
	readDone := make(chan struct{})
	// The arrival's own prune (pruneBGShellOverCap) also reads the pending
	// debt through the bound facts, before the check exists; only the
	// CHECK's rows read is the observation under test, so the hook stays
	// disarmed until the check goroutine starts.
	var armed atomic.Bool
	var readOnce sync.Once
	BindCoordinatorBatchCutoverFacts(f.coord, readObservingFacts{
		BatchCutoverFacts: nodeFacts,
		afterRead: func() {
			if !armed.Load() {
				return
			}
			readOnce.Do(func() {
				observedCount = f.coord.bgShellOverCapCount(f.sessID)
				close(readDone)
			})
		},
	})
	ctx := context.Background()
	for range maxConsecutiveAutoResumes {
		f.coord.bumpConsecutiveResume(f.sessID)
	}
	f.seedOverCapCompletion(ctx, "over-cap completion #1")

	// Park one REAL arrival mid-step: row committed, slot decision pending.
	inserted := make(chan struct{})
	releaseInsert := make(chan struct{})
	park := func() {
		inserted <- struct{}{}
		<-releaseInsert
	}
	bgArrivalInsertedSeam.Store(&park)
	t.Cleanup(func() { bgArrivalInsertedSeam.Store(nil) })
	arrivalDone := make(chan bool, 1)
	go func() { arrivalDone <- f.coord.persistBGShellCompletion(f.sessID, "sh-pair", "done") }()
	<-inserted // the arrival holds the gate: row committed, mark pending

	reached := make(chan struct{})
	atGate := func() { close(reached) }
	readTurnFactsGateSeam.Store(&atGate)
	t.Cleanup(func() { readTurnFactsGateSeam.Store(nil) })
	type answer struct {
		deferred bool
		err      error
	}
	checkDone := make(chan answer, 1)
	armed.Store(true)
	go func() {
		d, err := capDeferred(ctx, f.coord, f.sessID)
		checkDone <- answer{d, err}
	}()
	<-reached // the check is at the gate; the gate being held, it parks there

	// Serialization proof: with the gate held by the parked arrival the
	// check cannot have completed — it is parked at the gate above. Under
	// the deleted-acquisition mutation this select is scheduling-dependent
	// (documented in the schedule analysis).
	var res answer
	early := false
	select {
	case res = <-checkDone:
		// The only result was consumed: record the failure, but still
		// release the parked arrival below so the test cannot hang.
		early = true
		t.Error("the check finished while the arrival was still parked: the gate did not serialise it")
	default:
	}

	close(releaseInsert) // the arrival's slot decision commits; the gate opens
	if !early {
		res = <-checkDone
	}
	<-arrivalDone
	<-readDone

	require.NoError(t, res.err)
	require.True(t, res.deferred,
		"rows + over-cap marks are ONE observation: both completions are over the cap")
	require.EqualValues(t, 2, observedCount,
		"the over-cap state captured at the check's own rows read, inside the gate")
	require.EqualValues(t, 2, f.coord.bgShellOverCapCount(f.sessID),
		"the parked arrival's mark is part of the same pair")
}

// P1-3 of the R-ARB-2 review: an over-cap completion landing in the seam
// between the DB half and the arrival gate must be seen by the same decision
// -- the debt rows are read UNDER bgArrival, so the completion's row is in
// them and its over-cap mark is kept; the decision defers, it does not run.
//
// Revert-check: reading the rows before the gate (the pre-P1-3 order) misses
// the row: the debt does not read bg-shell-only, the decision runs (VRun),
// and the stale owed-set prune erases the over-cap mark -- every assertion
// goes red.
func TestBGShellCap_OverCapCompletionInTheSeamIsKeptAndDefers(t *testing.T) {
	ctx := context.Background()
	f, _ := newBGShellCapFixture(t, "cap-seam", attemptFixtureOpts{noIdle: true})
	for range maxConsecutiveAutoResumes {
		f.coord.bumpConsecutiveResume(f.sessID)
	}

	seam := func() {
		// An over-cap completion lands exactly between the DB half and the
		// gate: durable retained notice plus its denied slot.
		id, err := f.store.InsertSessionNoticeReturningID(ctx, f.sessID, session.NoticeKindBGShellDone, "done", true, "")
		require.NoError(t, err)
		require.False(t, f.coord.arb.ClaimAutoResumeSlot(f.sessID, id, true), "no slot left: over the cap")
	}
	readTurnFactsGateSeam.Store(&seam)
	t.Cleanup(func() { readTurnFactsGateSeam.Store(nil) })

	deferred, err := capDeferred(ctx, f.coord, f.sessID)
	require.NoError(t, err)
	require.True(t, deferred, "the debt is entirely over-cap completions: defer, not VRun")
	require.EqualValues(t, 1, f.coord.bgShellOverCapCount(f.sessID), "the completion's mark is not pruned by the stale read")
	v := f.coord.drainPermitted(ctx, f.sessID, false)
	require.Equal(t, drainDeferred, v.Kind)
	require.Contains(t, v.Reason, "cap reached")
}

// waitFor receives one value from ch with a hard deadline ceiling. It is
// event-driven: the timer is armed once and fires only if the event never
// arrives; it never sleeps or polls.
func waitFor[T any](t *testing.T, ch <-chan T, ceiling time.Duration, what string) T {
	t.Helper()
	timer := time.NewTimer(ceiling)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for %s", ceiling, what)
		var zero T
		return zero
	}
}

// bgCapGateProbe is the second-lock probe. Its frame name is unique on
// purpose: runtime.Stack output identifies the probe goroutine by it. It
// records ownership BEFORE publishing the result, so no consumer of the
// result channel can miss an acquired-but-unreleased gate.
func bgCapGateProbe(c *coordinator, entered chan struct{}, acquired chan<- error, owns *atomic.Bool, ctx context.Context) {
	close(entered)
	err := c.bgArrival.Lock(ctx)
	owns.Store(err == nil)
	acquired <- err
}

// probeParkedInLock reports whether the bgCapGateProbe goroutine is PARKED
// inside ContextMutex.Lock right now: its runtime.Stack block shows a parked
// channel status on the goroutine header and the Lock frame directly above
// the unique probe frame. This is direct evidence of a blocked acquisition,
// not an inference from timeouts or cancellation.
func probeParkedInLock(t *testing.T) bool {
	t.Helper()
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	for _, g := range strings.Split(string(buf[:n]), "\n\n") {
		if !strings.Contains(g, "agent.bgCapGateProbe") {
			continue
		}
		header := g
		if i := strings.IndexByte(g, '\n'); i >= 0 {
			header = g[:i]
		}
		parked := strings.Contains(header, "[select]") ||
			strings.Contains(header, "[chan send]") ||
			strings.Contains(header, "[semaphore]")
		inLock := strings.Contains(g, "ContextMutex).Lock")
		return parked && inLock
	}
	return false
}

// The completion's row insert and its slot decision are ONE step for the cap
// check: the arrival holds bgArrival from before the insert to after the
// decision, so a check never sees a row whose slot decision (a slot, or an
// recorded over-cap id) has not been made yet -- it would take an over-cap row for a
// slot row and launch it.
//
// The oracle is a direct second-lock probe with stack-observed blocking. A
// REAL persist call is parked at bgArrivalInsertedSeam -- synchronously
// inside persistBGShellCompletion, between the insert and the decision,
// while the persist call is active -- so at that moment the fixture
// (isolated, not parallel) has exactly one possible owner of this
// coordinator's bgArrival: the parked arrival itself. The probe then calls
// bgArrival.Lock with a context that is NEVER cancelled while the arrival is
// parked, so its select has no cancel-vs-free race: with the gate held, the
// send case is not ready and the probe parks inside Lock -- observed
// directly as a parked [select] stack with the Lock frame above
// agent.bgCapGateProbe; with the gate dropped, the send case is the only
// ready one and the probe acquires immediately. Every wait ends on an event
// (seam handoff, probe result, stack observation) with a deadline ceiling;
// the stack loop advances with runtime.Gosched and a hard diagnostic
// deadline; nothing sleeps.
//
// Revert-check: dropping the gate (the BgArrivalLock/Unlock pair) from
// persistBGShellCompletion (BackgroundComponent.PersistBGShellCompletion,
// internal/agent/runtime/bground/background.go) leaves bgArrival free while
// the arrival is parked at the seam. The probe's Lock then succeeds at once,
// the stack never shows it parked, and the FIRST ASSERTION TO FAIL is
// require.False(t, acquired, "bgArrival was FREE while the arrival was
// parked ..."). If neither acquisition nor parking is observed within the
// ceiling, t.Fatalf fails the test instead.
func TestBGShellCap_ArrivalHoldsTheGateBetweenInsertAndSlotDecision(t *testing.T) {
	ctx, cancelCtx := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancelCtx()
	f, _ := newBGShellCapFixture(t, "cap-atomic", attemptFixtureOpts{noIdle: true})
	for range maxConsecutiveAutoResumes {
		f.coord.bumpConsecutiveResume(f.sessID)
	}

	// Park one REAL arrival mid-step: row committed, slot decision pending.
	// inserted is buffered so the seam handoff never blocks the arrival on
	// a failed/slow test path.
	inserted := make(chan struct{}, 1)
	releaseInsert := make(chan struct{})
	park := func() {
		inserted <- struct{}{}
		<-releaseInsert
	}
	bgArrivalInsertedSeam.Store(&park)
	arrivalDone := make(chan bool, 1)
	arrivalFinished := make(chan struct{}) // closed only: unconsumable join event
	probeEntered := make(chan struct{})
	probeAcquired := make(chan error, 1)
	probeDone := make(chan struct{}) // closed only: unconsumable join event
	probeCtx, cancelProbe := context.WithCancel(context.Background())
	// probeOwnsGate records that the probe's Lock returned nil and its
	// ownership of bgArrival has not been released yet. The flag is set at
	// the source, inside bgCapGateProbe, as soon as Lock returns nil and
	// before the result is published; no consumer sets it. Whoever releases
	// the gate (the explicit Unlock on the normal path, or t.Cleanup after
	// joining the probe) clears it, so cleanup can never leak a held mutex
	// -- including when the nil result was never consumed before a Fatal.
	// A cancelled probe returns an error and never owns the gate.
	var probeOwnsGate atomic.Bool
	var releaseOnce sync.Once
	openGate := func() {
		releaseOnce.Do(func() { close(releaseInsert) })
	}
	t.Cleanup(func() {
		bgArrivalInsertedSeam.Store(nil)
		cancelProbe() // unblocks a probe still parked in Lock on a failure path
		openGate()    // unblocks the parked arrival on any failure path
		select {
		case <-probeDone: // closed, never drained: reliable regardless of result consumption
		case <-time.After(10 * time.Second):
			t.Error("the probe goroutine did not finish after the gate was released")
		}
		select {
		case <-arrivalFinished: // closed, never drained
		case <-time.After(10 * time.Second):
			t.Error("the arrival goroutine did not finish after the seam release")
		}
		// The probe has returned (joined above): if it still owns the gate
		// -- e.g. its nil result was never consumed on a failure path --
		// release it here. A cancelled probe returned an error and owns
		// nothing.
		if probeOwnsGate.CompareAndSwap(true, false) {
			f.coord.bgArrival.Unlock()
		}
	})

	go func() {
		arrivalDone <- f.coord.persistBGShellCompletion(f.sessID, "sh", "done")
		close(arrivalFinished)
	}()
	waitFor(t, inserted, 10*time.Second, "the arrival to reach the seam")
	require.True(t, f.hasDebt(ctx), "the row is durable before the decision")

	// The second lock: with the gate held by the parked arrival the probe
	// must park inside Lock; the probe context is not cancelled during this
	// phase, so a free gate can only end in acquisition.
	go func() {
		bgCapGateProbe(f.coord, probeEntered, probeAcquired, &probeOwnsGate, probeCtx)
		close(probeDone)
	}()
	waitFor(t, probeEntered, 10*time.Second, "the probe to enter Lock")

	// Wait for exactly one of: the probe acquired (gate free -- the
	// mutation) or its stack shows it parked inside Lock (gate held by the
	// parked arrival). The stack observation is diagnostic-polled with
	// Gosched under a hard deadline; no sleeps.
	deadline := time.Now().Add(10 * time.Second)
	var acquired bool
parkedLoop:
	for {
		select {
		case <-probeAcquired:
			acquired = true // ownership was recorded by bgCapGateProbe itself
			break parkedLoop
		default:
		}
		if probeParkedInLock(t) {
			break parkedLoop
		}
		if time.Now().After(deadline) {
			t.Fatalf("the probe neither acquired bgArrival nor parked inside it within the %s ceiling", 10*time.Second)
		}
		runtime.Gosched()
	}
	require.False(t, acquired,
		"bgArrival was FREE while the arrival was parked at bgArrivalInsertedSeam: the gate is dropped from persistBGShellCompletion")
	require.True(t, probeParkedInLock(t),
		"the probe must be parked inside bgArrival.Lock while the arrival is parked at the seam: the parked persist call owns the gate")
	select {
	case err := <-probeAcquired: // ownership was recorded by bgCapGateProbe itself
		t.Fatalf("the probe acquired the gate while the arrival was parked: err=%v", err)
	default:
	}

	// Release the seam: the arrival's slot decision commits, the gate opens,
	// and the probe -- which was blocked -- acquires only now.
	openGate()
	require.False(t, waitFor(t, arrivalDone, 10*time.Second, "the arrival to finish"), "no slot left")
	probeErr := waitFor(t, probeAcquired, 10*time.Second, "the probe to acquire the released gate")
	require.NoError(t, probeErr,
		"the gate is released after the seam: the probe acquires only once the arrival is done")
	f.coord.bgArrival.Unlock()
	probeOwnsGate.Store(false) // ownership released on the normal path
	require.EqualValues(t, 1, f.coord.bgShellOverCapCount(f.sessID))
}

// claimAutoResumeSlot spends a slot only while slots remain, and counts as over-cap
// (by row id) exactly the completions refused because every slot is spent (whatever else
// would have refused them); a refusal with slots left (Stop, auto-resume off)
// is not counted.
//
// Revert-check: dropping the over-cap record turns the count assertions red;
// counting every refusal turns the "slots left" assertions red.
func TestClaimAutoResume_CountsOnlyRefusalsForLackOfASlot(t *testing.T) {
	f, _ := newBGShellCapFixture(t, "claim-over-cap", attemptFixtureOpts{})
	sid := f.sessID

	f.coord.suspendAutoResume(sid)
	require.False(t, f.coord.claimAutoResumeSlot(sid, 1, true), "Stop suspended automatic turns")
	require.Zero(t, f.coord.bgShellOverCapCount(sid), "a refusal with slots left is not over-cap")
	f.coord.resetConsecutiveResume(sid)

	f.coord.cfg.Config().Options.AutoResumeOnJobDone = boolPtr(false)
	require.False(t, f.coord.claimAutoResumeSlot(sid, 2, false), "auto-resume is off")
	require.Zero(t, f.coord.bgShellOverCapCount(sid))
	f.coord.cfg.Config().Options.AutoResumeOnJobDone = boolPtr(true)

	for i := range maxConsecutiveAutoResumes {
		require.True(t, f.coord.claimAutoResumeSlot(sid, int64(10+i), true))
	}
	require.False(t, f.coord.claimAutoResumeSlot(sid, 20, true))
	require.False(t, f.coord.claimAutoResumeSlot(sid, 21, true))
	require.EqualValues(t, 2, f.coord.bgShellOverCapCount(sid))
	require.False(t, f.coord.claimAutoResumeSlot(sid, 21, true), "the same row is one id")
	require.EqualValues(t, 2, f.coord.bgShellOverCapCount(sid))
	require.False(t, f.coord.claimAutoResumeSlot(sid, 0, true), "a completion with no row (insert failed) is refused")
	require.EqualValues(t, 2, f.coord.bgShellOverCapCount(sid), "and records nothing: there is no row to defer")
	require.Equal(t, maxConsecutiveAutoResumes, f.coord.consecutiveResume(sid), "the slot count stops at the cap")

	f.coord.suspendAutoResume(sid)
	require.False(t, f.coord.claimAutoResumeSlot(sid, 22, true))
	require.EqualValues(t, 3, f.coord.bgShellOverCapCount(sid), "a suspended completion after the cap is still over it")
}

// With every slot spent, a re-check whose cap state cannot be read fails CLOSED
// like every policy input: deferred, asking for a re-check tick (the gate
// variant of the error is pinned by
// TestBGShellCapDeferred_BlockedByAnArrivalInFlightFailsClosed).
//
// Revert-check: ignoring the arbiter read error in drainPolicy allows the
// launch and turns this red.
func TestDrainPolicy_CapStateUnreadableFailsClosed(t *testing.T) {
	ctx := context.Background()
	f, _ := newBGShellCapFixture(t, "cap-state-readerr", attemptFixtureOpts{})
	f.seedDebt(ctx, "call-1", false)
	for range maxConsecutiveAutoResumes {
		f.coord.bumpConsecutiveResume(f.sessID)
	}
	f.exec(ctx, `ALTER TABLE session_notices RENAME TO fx_session_notices`)

	v := f.coord.drainPolicy(ctx, f.sessID, false)

	require.Equal(t, drainDeferred, v.Kind, "an unreadable cap state must never allow a Drain")
	require.True(t, v.Recheck)
	require.Error(t, v.Err)
	require.Equal(t, "launch decision input unreadable", v.Reason)
}
