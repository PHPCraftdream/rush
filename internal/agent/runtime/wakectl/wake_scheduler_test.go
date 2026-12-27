// Stage-4b wake-scheduler tests (wake_scheduler.go). All time is injected
// (the scheduler's now/after fields): no sleeps for synchronization — the
// test advances the clock and fires the timer channel itself, and the
// scheduler's after callback reports each re-arm on a channel so every
// step is a deterministic handoff. Revert-checks are noted per test.

package wakectl

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session"
	sessionwake "github.com/PHPCraftdream/rush/internal/session/state/sessionwake"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

// schedFx is the deterministic wake-scheduler fixture: a migrated SQLite
// store, a manual clock, a manual timer channel, and a recorded wake
// delivery.
type schedFx struct {
	t     *testing.T
	store *sessionwake.WakeScheduleStore
	q     *db.Queries
	conn  *sql.DB
	ctx   context.Context

	clock atomic.Int64 // UnixNano; the scheduler's now()

	mu     sync.Mutex
	timerC chan time.Time     // the channel the run loop is currently parked on
	waits  []time.Duration    // every duration after() was called with
	armed  chan time.Duration // one send per after() call
	woken  chan string        // one send per delivered wake
}

func newSchedFx(t *testing.T) *schedFx {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })
	_, err = conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
	require.NoError(t, err)

	fx := &schedFx{
		t:      t,
		store:  sessionwake.NewWakeScheduleStore(conn),
		q:      db.New(conn),
		conn:   conn,
		ctx:    ctx,
		timerC: make(chan time.Time, 1),
		armed:  make(chan time.Duration, 32),
		woken:  make(chan string, 32),
	}
	fx.setBase(time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC))
	return fx
}

func (fx *schedFx) setBase(base time.Time) {
	fx.clock.Store(base.UnixNano())
}

func (fx *schedFx) now() time.Time { return time.Unix(0, fx.clock.Load()) }

// start builds and starts a scheduler over fx.store, waiting for its
// startup lease recovery to complete and for the first timer arm.
func (fx *schedFx) start(leaseOwner string) *Scheduler {
	s := newWakeScheduler(fx.store, leaseOwner, func(_ context.Context, sessionID string) {
		fx.woken <- sessionID
	})
	s.now = fx.now
	s.after = fx.after
	s.Start()
	fx.t.Cleanup(s.Stop)
	<-s.started
	<-fx.armed // the initial arm
	return s
}

func (fx *schedFx) after(d time.Duration) <-chan time.Time {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	fx.waits = append(fx.waits, d)
	fx.timerC = make(chan time.Time, 1)
	fx.armed <- d
	return fx.timerC
}

// lastWait returns the most recent after() duration.
func (fx *schedFx) lastWait() time.Duration {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	require.NotEmpty(fx.t, fx.waits)
	return fx.waits[len(fx.waits)-1]
}

// reschedule arms the scheduler around sessionID's current nearest due and
// returns the wait it chose.
func (fx *schedFx) reschedule(s *Scheduler) time.Duration {
	s.reschedule()
	return <-fx.armed
}

// fire advances the clock by d and releases the current timer.
func (fx *schedFx) fire(d time.Duration) {
	fx.clock.Store(fx.now().Add(d).UnixNano())
	fx.mu.Lock()
	c := fx.timerC
	fx.mu.Unlock()
	require.NotNil(fx.t, c)
	c <- time.Now()
}

func (fx *schedFx) createOnce(owner string, delay time.Duration) sessionwake.CreateWakeScheduleParams {
	return sessionwake.CreateWakeScheduleParams{Owner: owner, Kind: sessionwake.WakeKindOnce, Message: "check it", RunAt: fx.now().Add(delay)}
}

// insertLoop writes a loop schedule directly, bypassing CreateSchedule's
// ≥300s validation: the worker reads whatever next_run_at/every_ms say, and
// sub-minute intervals keep every timer wait under the 60s recompute cap
// so the deterministic harness can target it exactly.
func (fx *schedFx) insertLoop(owner string, runAt, every time.Duration, maxRuns int, until *time.Time) db.WakeSchedule {
	var maxRunsN, untilN sql.NullInt64
	if maxRuns > 0 {
		maxRunsN = sql.NullInt64{Int64: int64(maxRuns), Valid: true}
	}
	if until != nil {
		untilN = sql.NullInt64{Int64: until.Unix(), Valid: true}
	}
	now := fx.now().Unix()
	row, err := fx.q.InsertWakeSchedule(fx.ctx, db.InsertWakeScheduleParams{
		ID:             "wake_test_loop_" + strconv.FormatInt(now, 10) + "_" + owner,
		OwnerSessionID: owner, Kind: "loop", Message: "tick",
		NextRunAt: fx.now().Add(runAt).Unix(), EveryMs: every.Milliseconds(),
		MaxRuns: maxRunsN, UntilAt: untilN, CreatedAt: now, UpdatedAt: now,
	})
	require.NoError(fx.t, err)
	return row
}

func (fx *schedFx) noticeCount(owner string) int {
	rows, err := fx.q.ListSessionNoticesForOwner(fx.ctx, owner)
	require.NoError(fx.t, err)
	n := 0
	for _, r := range rows {
		if r.Kind == session.NoticeKindWakeFired {
			n++
		}
	}
	return n
}

func (fx *schedFx) schedule(id string) db.WakeSchedule {
	row, err := fx.q.GetWakeSchedule(fx.ctx, id)
	require.NoError(fx.t, err)
	return row
}

// TestWakeScheduler_OnceFiresOneWakeOneNotice: a due once schedule produces
// exactly one wake and one wake_fired notice, marks the row done, and a
// later tick does not fire it again.
//
// Revert-check performed: made fireDue skip FireOccurrence (continue
// before the call) — this test FAILED (deadlock waiting for the wake that
// never came). Restored; re-ran, passed.
func TestWakeScheduler_OnceFiresOneWakeOneNotice(t *testing.T) {
	fx := newSchedFx(t)
	s := fx.start("w1")

	row, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("sess-1", 10*time.Second), fx.now())
	require.NoError(t, err)
	wait := fx.reschedule(s)
	require.Equal(t, 10*time.Second, wait, "the timer must target the schedule's due time")

	fx.fire(10 * time.Second)
	require.Equal(t, "sess-1", <-fx.woken)
	require.Equal(t, 1, fx.noticeCount("sess-1"))
	done := fx.schedule(row.ID)
	require.Equal(t, "done", done.State)

	// The recompute after the fire sees no schedule left: idle-cap wait.
	idle := <-fx.armed
	require.Equal(t, wakeSchedulerMaxWait, idle)

	// A second due tick must not re-fire.
	fx.fire(wakeSchedulerMaxWait)
	<-fx.armed
	require.Equal(t, 1, fx.noticeCount("sess-1"))
	select {
	case id := <-fx.woken:
		t.Fatalf("unexpected second wake for %s", id)
	default:
	}
}

// TestWakeScheduler_LoopMaxRunsAndGrid: loop fires in order on its grid,
// stops at max_runs, and a later tick is inert. The max_runs branch itself
// is store-level (FinishLoopWakeSchedule, SCHED-1; proven by
// TestWakeScheduleStore_LoopOrderAndMaxRuns in internal/session); this
// test pins the worker's end-to-end ordering on top of it.
func TestWakeScheduler_LoopMaxRunsAndGrid(t *testing.T) {
	fx := newSchedFx(t)
	s := fx.start("w1")

	row := fx.insertLoop("sess-1", 10*time.Second, 10*time.Second, 2, nil)
	require.Equal(t, 10*time.Second, fx.reschedule(s))

	for i := 0; i < 2; i++ {
		// After a fire the loop re-arms by itself; the armed read is the
		// sync point (a Reschedule here could fire a stale timer channel).
		if i > 0 {
			require.Equal(t, 10*time.Second, <-fx.armed)
		}
		fx.fire(10 * time.Second)
		require.Equal(t, "sess-1", <-fx.woken)
	}
	done := fx.schedule(row.ID)
	require.Equal(t, "done", done.State)
	// FinishLoopWakeSchedule (4a) leaves `occurrence` at the last ADVANCED
	// value; the final (finishing) fire is counted by its notice, not the
	// column.
	require.Equal(t, int64(1), done.Occurrence)
	require.Equal(t, 2, fx.noticeCount("sess-1"))

	require.Equal(t, wakeSchedulerMaxWait, <-fx.armed) // idle recompute
	fx.fire(wakeSchedulerMaxWait)
	require.Equal(t, 2, fx.noticeCount("sess-1"))
}

// TestWakeScheduler_LoopUntilStops: a loop whose next grid boundary would
// cross until finishes after the last in-bounds occurrence.
func TestWakeScheduler_LoopUntilStops(t *testing.T) {
	fx := newSchedFx(t)
	s := fx.start("w1")

	until := fx.now().Add(25 * time.Second)
	row := fx.insertLoop("sess-1", 10*time.Second, 10*time.Second, 0, &until)
	require.Equal(t, 10*time.Second, fx.reschedule(s))

	for i := 0; i < 2; i++ {
		if i > 0 {
			require.Equal(t, 10*time.Second, <-fx.armed)
		}
		fx.fire(10 * time.Second)
		<-fx.woken
	}
	done := fx.schedule(row.ID)
	require.Equal(t, "done", done.State)
	require.Equal(t, 2, fx.noticeCount("sess-1"))
}

// TestWakeScheduler_RestartRecoversWithoutDuplicates: a lease left claimed
// by a dead scheduler is recovered by a fresh worker on the same DB, and
// the occurrence fires exactly once across the restart.
func TestWakeScheduler_RestartRecoversWithoutDuplicates(t *testing.T) {
	fx := newSchedFx(t)
	s := fx.start("dead-worker")

	// Simulate the dead worker: it claimed the due occurrence and died
	// before firing (its lease outlives it until TTL expiry).
	_, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("sess-1", 10*time.Second), fx.now())
	require.NoError(t, err)
	fx.clock.Store(fx.now().Add(20 * time.Second).UnixNano())
	claimed, err := fx.store.ClaimDue(fx.ctx, "dead-worker", fx.now(), 10, session.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	s.Stop() // the "crash": its lease is now orphaned

	// Restart well past the lease TTL: recovery must hand the row over.
	fx.clock.Store(fx.now().Add(2 * session.WakeLeaseTTL).UnixNano())
	fx.start("fresh-worker")
	require.False(t, fx.schedule(claimed[0].ID).LeaseOwner.Valid,
		"startup recovery must have cleared the dead worker's lease")
	// The row is due NOW: the restart's first arm already targeted 0.
	require.Equal(t, time.Duration(0), fx.lastWait())
	fx.fire(0)
	require.Equal(t, "sess-1", <-fx.woken)
	require.Equal(t, 1, fx.noticeCount("sess-1"))
	require.Equal(t, "done", fx.schedule(claimed[0].ID).State)
}

// TestWakeScheduler_OverdueAfterDowntimeFiresOnceNoCatchUp: a loop overdue
// by many intervals after downtime fires ONE immediate occurrence and
// lands back on its original grid. The no-catch-up arithmetic lives in
// nextLoopRun (internal/session/wake_schedule_fire.go, proven by
// TestWakeScheduleStore_LoopSkipsMissedIntervals); the grid assertion here
// is the worker-level guard of SCHED-3.
func TestWakeScheduler_OverdueAfterDowntimeFiresOnceNoCatchUp(t *testing.T) {
	fx := newSchedFx(t)
	s := fx.start("w1")

	start := fx.now()
	row, err := fx.store.CreateSchedule(fx.ctx, sessionwake.CreateWakeScheduleParams{
		Owner: "sess-1", Kind: sessionwake.WakeKindLoop, Message: "tick",
		RunAt: start.Add(300 * time.Second), Every: 300 * time.Second,
	}, start)
	require.NoError(t, err)

	// Long downtime past 10 intervals, then the worker's timer (already
	// armed around the old due by the reschedule below) releases.
	fx.reschedule(s)
	fx.fire(10 * 300 * time.Second)
	require.Equal(t, "sess-1", <-fx.woken)
	require.Equal(t, 1, fx.noticeCount("sess-1"), "exactly one immediate occurrence, no catch-up")

	fresh := fx.schedule(row.ID)
	next := time.Unix(fresh.NextRunAt, 0)
	require.False(t, next.Before(fx.now()), "next_run_at must be in the future")
	require.Zero(t, next.Sub(start)%(300*time.Second), "next_run_at must stay on the original grid")
}

// TestWakeScheduler_TwoSchedulersOneOccurrence: two workers on the same DB
// racing the same due occurrence produce exactly one wake. The lease-CAS
// proof is store-level (TestWakeScheduleStore_ConcurrentClaimAndFire-
// IsExactlyOnce); this test pins the worker-level consequence.
func TestWakeScheduler_TwoSchedulersOneOccurrence(t *testing.T) {
	fx := newSchedFx(t)
	// CreateSchedule's own validation demands a ≥5s horizon; due-ness comes
	// from advancing the clock before the racing fireDue calls.
	_, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("sess-1", 5*time.Second), fx.now())
	require.NoError(t, err)
	fx.clock.Store(fx.now().Add(10 * time.Second).UnixNano())

	var wg sync.WaitGroup
	wg.Add(2)
	for _, owner := range []string{"w-a", "w-b"} {
		go func(owner string) {
			defer wg.Done()
			s := newWakeScheduler(fx.store, owner, func(_ context.Context, id string) { fx.woken <- id })
			s.now = fx.now
			s.after = func(time.Duration) <-chan time.Time { c := make(chan time.Time, 1); close(c); return c }
			s.fireDue()
		}(owner)
	}
	wg.Wait()

	select {
	case <-fx.woken:
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case id := <-fx.woken:
		t.Fatalf("second wake from %q", id)
	default:
	}
	require.Equal(t, 1, fx.noticeCount("sess-1"))
}

// TestWakeScheduler_CancelWhileWaiting: cancelling the schedule while the
// worker's timer is armed must never fire. The state-level refusal is
// SCHED-5's store-level proof (TestWakeScheduleStore_CancelIdempotentAnd-
// Owned); this pins the end-to-end no-fire.
func TestWakeScheduler_CancelWhileWaiting(t *testing.T) {
	fx := newSchedFx(t)
	s := fx.start("w1")

	row, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("sess-1", 10*time.Second), fx.now())
	require.NoError(t, err)
	fx.reschedule(s)

	require.NoError(t, fx.store.CancelSchedule(fx.ctx, "sess-1", row.ID, fx.now()))
	fx.fire(10 * time.Second)
	<-fx.armed // the post-tick recompute: fireDue has run to completion
	require.Equal(t, 0, fx.noticeCount("sess-1"))
	select {
	case id := <-fx.woken:
		t.Fatalf("fired a cancelled schedule, woke %s", id)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestWakeScheduler_DeliveryErrorKeepsOccurrence: a wake delivery that
// goes nowhere must not lose or duplicate the occurrence — the durable
// notice stays pending for the owner's next pull, and no later tick
// re-fires the (already terminal) schedule.
func TestWakeScheduler_DeliveryErrorKeepsOccurrence(t *testing.T) {
	fx := newSchedFx(t)
	// No woken reader wired: the "delivery" discards the event (a failed
	// wakeSession), like supervision's `_ = coord.wakeSession(...)`.
	s := newWakeScheduler(fx.store, "w1", func(context.Context, string) {})
	s.now = fx.now
	s.after = fx.after
	s.Start()
	fx.t.Cleanup(s.Stop)
	<-s.started
	<-fx.armed

	_, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("sess-1", 10*time.Second), fx.now())
	require.NoError(t, err)
	fx.reschedule(s)
	fx.fire(10 * time.Second)
	// The post-fire recompute is the sync point: fireDue has fully
	// committed by the time the loop re-arms (the wake callback here is a
	// no-op, so it provides no synchronization of its own).
	<-fx.armed

	require.Equal(t, 1, fx.noticeCount("sess-1"), "the durable notice must exist despite the failed delivery")
	fx.fire(wakeSchedulerMaxWait)
	<-fx.armed
	require.Equal(t, 1, fx.noticeCount("sess-1"), "no re-fire after a failed delivery")
}

// TestWakeScheduler_DeadOwnerNoLoop: a schedule whose owner session was
// deleted mid-lease (cascade) must not wake anyone, must not error, and
// must not loop on the row.
func TestWakeScheduler_DeadOwnerNoLoop(t *testing.T) {
	fx := newSchedFx(t)
	fx.start("w1")

	row, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("sess-gone", 10*time.Second), fx.now())
	require.NoError(t, err)
	// Make it due, then simulate the race: another claimant holds the lease
	// while the owner session disappears (the schedule row cascades away).
	fx.clock.Store(fx.now().Add(10 * time.Second).UnixNano())
	claimed, err := fx.store.ClaimDue(fx.ctx, "other", fx.now(), 10, session.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	_, err = fx.conn.ExecContext(fx.ctx, `DELETE FROM wake_schedules WHERE id = ?`, row.ID)
	require.NoError(t, err)

	fx.fire(0)
	<-fx.armed // the post-tick recompute: fireDue has run to completion
	require.Equal(t, 0, fx.noticeCount("sess-gone"))
	select {
	case id := <-fx.woken:
		t.Fatalf("woke a deleted session: %s", id)
	default:
	}
}

func TestWakeScheduler_StopCancelsAndJoinsDispatchedWake(t *testing.T) {
	fx := newSchedFx(t)
	entered := make(chan struct{})
	cancelled := make(chan struct{})
	returned := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	s := newWakeScheduler(fx.store, "w1", func(ctx context.Context, _ string) {
		close(entered)
		defer close(returned)
		select {
		case <-ctx.Done():
			close(cancelled)
			<-release
		case <-release:
		}
	})
	s.now = fx.now
	s.after = fx.after
	s.Start()
	t.Cleanup(s.Stop)
	select {
	case <-s.started:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler startup timed out")
	}
	select {
	case <-fx.armed:
	case <-time.After(2 * time.Second):
		t.Fatal("initial timer arm timed out")
	}

	_, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("sess-1", 5*time.Second), fx.now())
	require.NoError(t, err)
	s.reschedule()
	select {
	case <-fx.armed:
	case <-time.After(2 * time.Second):
		t.Fatal("rescheduled timer arm timed out")
	}
	fx.fire(5 * time.Second)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("wake dispatch did not start")
	}

	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not cancel the dispatched wake context")
	}
	select {
	case <-stopped:
		t.Fatal("Stop returned before the dispatched wake returned")
	case <-time.After(50 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatched wake did not return after release")
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not join the dispatched wake")
	}
}

// TestWakeScheduler_StopExitsGoroutine: Stop terminates the worker
// goroutine (no leak), and is idempotent + nil-safe.
func TestWakeScheduler_StopExitsGoroutine(t *testing.T) {
	fx := newSchedFx(t)
	s := fx.start("w1")
	s.Stop()
	s.Stop() // idempotent
	var nilS *Scheduler
	nilS.Stop() // nil-safe
	goleak.VerifyNone(t, goleak.IgnoreCurrent())
}

// TestWakeScheduler_OverdueOnceImmediateArmOnStart: a once schedule whose
// deadline passed while the worker was down is armed at zero and fired on
// the very first tick after start — the arm is 0, the owner is woken once,
// and exactly one durable wake_fired notice (carrying the exact schedule
// ID) exists. The clock is advanced past the deadline BEFORE the scheduler
// starts, so the first nextWait() read must clamp the negative wait to 0.
//
// Revert-check NOT performed (documented intent): make nextWait ignore
// s.now() and use time.Now() instead — because this test's fixture base is
// set an hour ahead of the real wall clock, the due time sits clearly in the
// FUTURE relative to time.Now() (about 1h10m away), so a reverted nextWait
// would compute a positive wait (likely capped at wakeSchedulerMaxWait),
// failing the require below that the
// initial timer arm is 0 for the overdue schedule.
func TestWakeScheduler_OverdueOnceImmediateArmOnStart(t *testing.T) {
	fx := newSchedFx(t)
	// Push the fixture base an hour into the future relative to the real
	// wall clock: the documented revert substitutes time.Now() for s.now(),
	// which must then see the clearly FUTURE due time (about 1h10m ahead of
	// real time.Now()) and arm at a positive wait (likely capped at
	// wakeSchedulerMaxWait), failing the decisive zero-arm assertion below.
	fx.setBase(time.Now().Add(time.Hour))

	// The due time is future relative to fx.now() when created...
	row, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("sess-1", 10*time.Second), fx.now())
	require.NoError(t, err)

	// ...then downtime: the clock jumps past the deadline before start.
	fx.clock.Store(fx.now().Add(30 * time.Second).UnixNano())

	// Zero-duration timers deliver immediately (test-only behavior); other
	// durations go through the manual timer harness. Every arm is recorded.
	s := newWakeScheduler(fx.store, "w1", func(_ context.Context, sessionID string) {
		fx.woken <- sessionID
	})
	s.now = fx.now
	s.after = func(d time.Duration) <-chan time.Time {
		fx.mu.Lock()
		fx.waits = append(fx.waits, d)
		c := fx.timerC
		if d == 0 {
			c = make(chan time.Time, 1)
			c <- time.Unix(0, fx.clock.Load())
		}
		fx.mu.Unlock()
		fx.armed <- d
		return c
	}
	s.Start()
	t.Cleanup(s.Stop)
	<-s.started

	// Decisive assertion: the first arm is exactly 0 for the overdue row.
	require.Equal(t, time.Duration(0), <-fx.armed, "an overdue schedule must arm the timer at zero")
	require.Equal(t, "sess-1", <-fx.woken)

	// The post-fire re-arm is the sync point: fireDue has fully committed.
	// The once schedule is done, so the recompute falls back to the idle cap.
	require.Equal(t, wakeSchedulerMaxWait, <-fx.armed)

	// Exactly one durable notice, and its text carries the exact schedule ID.
	rows, err := fx.q.ListSessionNoticesForOwner(fx.ctx, "sess-1")
	require.NoError(t, err)
	fired := 0
	for _, r := range rows {
		if r.Kind == session.NoticeKindWakeFired {
			fired++
			require.Contains(t, r.Text, row.ID, "notice text must carry the exact schedule ID")
		}
	}
	require.Equal(t, 1, fired)

	// A later tick must not duplicate the wake or the notice. The scheduler
	// delivers wakes from goroutines tracked by dispatchWG, so the callback
	// for the later tick may still be in flight; drain the re-arm first and
	// then Stop() (cancel + join) so no late duplicate can land after the
	// non-blocking check below. Stop is idempotent; t.Cleanup still holds.
	fx.fire(wakeSchedulerMaxWait)
	<-fx.armed
	s.Stop()
	require.Equal(t, 1, fx.noticeCount("sess-1"))
	select {
	case id := <-fx.woken:
		t.Fatalf("unexpected duplicate wake for %s", id)
	default:
	}
}

func newWakeScheduler(store *sessionwake.WakeScheduleStore, leaseOwner string, wake func(context.Context, string)) *Scheduler {
	return buildScheduler(store, leaseOwner, wake, time.Now, time.After)
}

// TestTreeClaimBackoffRecovery: a routed tree whose database refuses the
// claim write must back the worker off to the idle cap without losing the
// schedule, and the first successful tick after the refusal is removed must
// fire the occurrence and clear the claim-failure latch.
func TestTreeClaimBackoffRecovery(t *testing.T) {
	t.Setenv(treestore.SwitchEnv, "1")
	// Capture the scheduler's slog output: the claim-failure latch is
	// observable only through the single latched log line.
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })
	fx := newSchedFx(t)
	tree := treestore.OpenForLayout(fx.ctx, t.TempDir(), "per_tree")
	require.NotNil(t, tree)
	t.Cleanup(func() { _ = tree.Close() })
	require.NoError(t, tree.ReserveTreeRoot(fx.ctx, "owner"))
	conns, release, err := tree.Lease(fx.ctx, "owner")
	require.NoError(t, err)
	_, err = conns.Write.ExecContext(fx.ctx,
		`INSERT INTO sessions(id, title, updated_at, created_at) VALUES('owner', 't', 0, 0)`)
	require.NoError(t, err)
	_, err = conns.Write.ExecContext(fx.ctx, `CREATE TRIGGER fail_claim
		BEFORE UPDATE OF lease_owner ON wake_schedules
		WHEN NEW.lease_owner IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
	require.NoError(t, err)
	release()

	// A second, healthy tree with a loop schedule proves the worker keeps
	// serving other trees while the failing tree is backed off.
	require.NoError(t, tree.ReserveTreeRoot(fx.ctx, "healthy"))
	conns, release, err = tree.Lease(fx.ctx, "healthy")
	require.NoError(t, err)
	_, err = conns.Write.ExecContext(fx.ctx,
		`INSERT INTO sessions(id, title, updated_at, created_at) VALUES('healthy', 't', 0, 0)`)
	require.NoError(t, err)
	release()

	fx.store.Routed(tree)
	fireDueParams := fx.createOnce("owner", time.Minute)
	fireDue, err := fx.store.CreateSchedule(fx.ctx, fireDueParams, fx.now())
	require.NoError(t, err)
	p := fx.createOnce("healthy", 70*time.Second)
	until := fx.now().Add(80 * time.Second)
	p.Kind, p.Every, p.Until = sessionwake.WakeKindLoop, 300*time.Second, &until
	_, err = fx.store.CreateSchedule(fx.ctx, p, fx.now())
	require.NoError(t, err)
	scheduler := fx.start("worker")
	fx.fire(time.Minute)

	// The healthy loop fires first (due at 70s, past the 60s mark): the
	// worker arms at 10s to reach it, then at 50s for the capped recompute.
	require.Equal(t, 10*time.Second, <-fx.armed)
	fx.fire(10 * time.Second)
	require.Equal(t, 50*time.Second, <-fx.armed)
	select {
	case id := <-fx.woken:
		require.Equal(t, "healthy", id)
	case <-time.After(2 * time.Second):
		t.Fatal("the healthy tree's loop occurrence never fired")
	}
	fx.fire(50 * time.Second)
	require.Equal(t, wakeSchedulerMaxWait, <-fx.armed)
	// The latch suppresses repeats: exactly one log line across two failures.
	require.Equal(t, 1, strings.Count(logBuf.String(), "wake scheduler: claim due failed"),
		"two refused ticks must log the claim failure exactly once")

	// While the originally sampled IDs are all still active, an added
	// sibling must NOT retire the backoff: only a changed set can.
	sibling, err := fx.store.CreateSchedule(fx.ctx, fx.createOnce("owner", 45*time.Second), fx.now())
	require.NoError(t, err)
	require.Equal(t, wakeSchedulerMaxWait, fx.reschedule(scheduler),
		"a sibling schedule alongside the original work keeps the backoff")
	_, err = fx.store.CancelScheduleReport(fx.ctx, "owner", sibling.ID, fx.now())
	require.NoError(t, err)

	// Recreate work BEFORE the next scan: the changed active set must
	// retire the failed claim's backoff without any observed empty scan,
	// and the following independent failure must log a fresh line.
	cancelled, err := fx.store.CancelScheduleReport(fx.ctx, "owner", fireDue.ID, fx.now())
	require.NoError(t, err)
	require.True(t, cancelled)
	_, err = fx.store.CreateSchedule(fx.ctx, fx.createOnce("owner", 10*time.Second), fx.now())
	require.NoError(t, err)
	// The recreated schedule reuses the cap timer armed before the
	// cancel/recreate, so it must fire with no reschedule at all.
	fx.fire(wakeSchedulerMaxWait)
	require.Equal(t, wakeSchedulerMaxWait, <-fx.armed)
	require.Equal(t, 2, strings.Count(logBuf.String(), "wake scheduler: claim due failed"),
		"an independent failure after recreate must log again")

	// Recover: drop the refusal, then the next capped tick claims and fires.
	conns, release, err = tree.Lease(fx.ctx, "owner")
	require.NoError(t, err)
	_, err = conns.Write.ExecContext(fx.ctx, `DROP TRIGGER fail_claim`)
	require.NoError(t, err)
	release()

	fx.fire(wakeSchedulerMaxWait)
	require.Equal(t, wakeSchedulerMaxWait, <-fx.armed)
	select {
	case owner := <-fx.woken:
		require.Equal(t, "owner", owner)
	case <-time.After(2 * time.Second):
		t.Fatal("the recovered claim never fired the occurrence")
	}

	// The empty scan retires retry for the tree; a fresh claim failure logs again.
	conns, release, err = tree.Lease(fx.ctx, "owner")
	require.NoError(t, err)
	_, err = conns.Write.ExecContext(fx.ctx, `CREATE TRIGGER fail_claim
		BEFORE UPDATE OF lease_owner ON wake_schedules
		WHEN NEW.lease_owner IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
	require.NoError(t, err)
	release()
	_, err = fx.store.CreateSchedule(fx.ctx, fx.createOnce("owner", time.Minute), fx.now())
	require.NoError(t, err)
	fx.fire(time.Minute)
	require.Equal(t, wakeSchedulerMaxWait, <-fx.armed)
	require.Equal(t, 3, strings.Count(logBuf.String(), "wake scheduler: claim due failed"),
		"a fresh failure after recovery must log again")
}
