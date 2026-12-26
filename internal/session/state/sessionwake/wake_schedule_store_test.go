// sessionwake.WakeScheduleStore coverage (stage 4a): claim/lease CAS, exactly-once
// firing, loop advancement from the scheduled time (no catch-up), the
// 20-active limit, idempotent owner-checked cancel, session-delete cascade
// and `sessions reset` cancellation. All time is injected; no sleeps.

package sessionwake_test

import (
	"context"
	"database/sql"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session"
	sessionnotice "github.com/PHPCraftdream/rush/internal/session/state/sessionnotice"
	sessionwake "github.com/PHPCraftdream/rush/internal/session/state/sessionwake"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// wakeTestOwner is the seeded owner session every wake-schedule test runs
// against (self-contained since the async-job rerun fixture was removed).
const wakeTestOwner = "wake-owner"

// wakeFx is the wake-schedule test fixture: a real migrated SQLite DB plus
// a seeded owner session and an injected clock origin.
type wakeFx struct {
	t        *testing.T
	sqlDB    *sql.DB
	wake     *sessionwake.WakeScheduleStore
	q        *db.Queries
	messages message.Service
	ctx      context.Context
	base     time.Time
}

func newWakeFx(t *testing.T) *wakeFx {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })
	q := db.New(conn)
	require.NoError(t, seedSession(ctx, q, wakeTestOwner))
	return &wakeFx{
		t: t, sqlDB: conn, wake: sessionwake.NewWakeScheduleStore(conn),
		q: q, messages: message.NewService(q),
		ctx: ctx, base: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC),
	}
}

// sessionNoticeParams is the minimal build callback for sessionwake.PullSessionNotices
// used by the surviving session-notice/batch tests (re-declared here after
// the legacy notice_pull_test.go was removed; the real ones live behind the
// agent package boundary these tests exercise from the other side).
func sessionNoticeParams(row sessionnotice.SessionNoticeRow) message.CreateMessageParams {
	return message.CreateMessageParams{
		Role:                message.User,
		Parts:               []message.ContentPart{message.TextContent{Text: row.Text}},
		BackgroundJobNotice: true,
		NoticeKind:          row.Kind,
	}
}

// countMessages returns the number of messages rows for sessionID (shared
// by the surviving batch pull/tool-result tests).
func countMessages(t *testing.T, q *db.Queries, ctx context.Context, sessionID string) int64 {
	t.Helper()
	n, err := q.CountMessagesBySession(ctx, sessionID)
	require.NoError(t, err)
	return n
}

func (f *wakeFx) create(kind sessionwake.WakeKind, runAt time.Time, mut func(*sessionwake.CreateWakeScheduleParams)) db.WakeSchedule {
	f.t.Helper()
	p := sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: kind, Message: "check on it", RunAt: runAt}
	if kind == sessionwake.WakeKindLoop {
		p.Every = 300 * time.Second
	}
	if mut != nil {
		mut(&p)
	}
	row, err := f.wake.CreateSchedule(f.ctx, p, f.base)
	require.NoError(f.t, err)
	return row
}

func (f *wakeFx) get(id string) (db.WakeSchedule, error) {
	return f.wake.QueriesForTest().GetWakeSchedule(f.ctx, id)
}

func (f *wakeFx) noticeCount() int {
	rows, err := f.q.ListSessionNoticesForOwner(f.ctx, wakeTestOwner)
	require.NoError(f.t, err)
	n := 0
	for _, r := range rows {
		if r.Kind == sessionwake.NoticeKindWakeFired {
			n++
		}
	}
	return n
}

func TestWakeScheduleStore_CreateValidation(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	later := f.base.Add(time.Minute)
	cases := []struct {
		name string
		p    sessionwake.CreateWakeScheduleParams
	}{
		{"no owner", sessionwake.CreateWakeScheduleParams{Kind: sessionwake.WakeKindOnce, Message: "m", RunAt: later}},
		{"empty message", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKindOnce, RunAt: later}},
		{"long message", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKindOnce, Message: string(make([]rune, sessionwake.MaxWakeMessageLength+1)), RunAt: later}},
		{"once too soon", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKindOnce, Message: "m", RunAt: f.base.Add(time.Second)}},
		{"once in the past", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKindOnce, Message: "m", RunAt: f.base.Add(-time.Minute)}},
		{"once over horizon", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKindOnce, Message: "m", RunAt: f.base.Add(sessionwake.MaxWakeHorizon + time.Hour)}},
		{"loop interval too tight", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKindLoop, Message: "m", RunAt: later, Every: time.Minute}},
		{"loop max_runs too big", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKindLoop, Message: "m", RunAt: later, Every: 300 * time.Second, MaxRuns: sessionwake.MaxLoopRuns + 1}},
		{"loop until in the past", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKindLoop, Message: "m", RunAt: later, Every: 300 * time.Second, Until: &f.base}},
		{"unknown kind", sessionwake.CreateWakeScheduleParams{Owner: wakeTestOwner, Kind: sessionwake.WakeKind("cron"), Message: "m", RunAt: later}},
	}
	for _, tc := range cases {
		_, err := f.wake.CreateSchedule(f.ctx, tc.p, f.base)
		require.Error(f.t, err, tc.name)
	}
}

// SCHED-4: at most 20 active schedules per session; a cancel frees a slot.
func TestWakeScheduleStore_LimitTwentyActive(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	var firstID string
	for i := 0; i < sessionwake.MaxActiveWakeSchedulesPerSession; i++ {
		row := f.create(sessionwake.WakeKindOnce, f.base.Add(time.Duration(i+1)*time.Minute), nil)
		if i == 0 {
			firstID = row.ID
		}
	}
	_, err := f.wake.CreateSchedule(f.ctx, sessionwake.CreateWakeScheduleParams{
		Owner: wakeTestOwner, Kind: sessionwake.WakeKindOnce, Message: "m", RunAt: f.base.Add(time.Hour),
	}, f.base)
	require.ErrorIs(t, err, sessionwake.ErrWakeScheduleLimit)

	require.NoError(t, f.wake.CancelSchedule(f.ctx, wakeTestOwner, firstID, f.base))
	_, err = f.wake.CreateSchedule(f.ctx, sessionwake.CreateWakeScheduleParams{
		Owner: wakeTestOwner, Kind: sessionwake.WakeKindOnce, Message: "m", RunAt: f.base.Add(time.Hour),
	}, f.base)
	require.NoError(t, err, "a cancelled schedule frees a slot")
}

// SCHED-1: once fires exactly one occurrence and is done; a replayed fire
// with the same lease (or after done) changes nothing.
//
// REVERT CHECK: removing the `state='active'` guard from
// CompleteOnceWakeSchedule (or firing outside the CAS) lets the replayed
// sessionwake.FireOccurrence insert a second wake_fired notice; the count assertion
// below fails.
func TestWakeScheduleStore_OnceFiresExactlyOnce(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	due := f.base.Add(time.Minute)
	row := f.create(sessionwake.WakeKindOnce, due, nil)
	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", due, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	fire, err := f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", due)
	require.NoError(t, err)
	require.True(t, fire.Fired)
	require.True(t, fire.Done)

	again, err := f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", due)
	require.NoError(t, err)
	require.False(t, again.Fired, "the same lease must never fire twice")

	got, err := f.get(row.ID)
	require.NoError(t, err)
	require.Equal(t, "done", got.State)
	require.EqualValues(t, 1, f.noticeCount())
}

// SCHED-2: a live lease excludes a second claimant; an expired lease frees
// the row for another claimant, and recovery clears stale leases.
func TestWakeScheduleStore_LeaseExpiryHandsRowToAnotherClaimant(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	due := f.base.Add(time.Minute)
	f.create(sessionwake.WakeKindOnce, due, nil)

	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", due, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	again, err := f.wake.ClaimDue(f.ctx, "worker-2", due, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Empty(t, again, "a live lease must exclude another claimant")

	n, err := f.wake.RecoverExpiredLeases(f.ctx, due.Add(sessionwake.WakeLeaseTTL-time.Second))
	require.NoError(t, err)
	require.EqualValues(t, 0, n, "the lease has not expired yet")

	n, err = f.wake.RecoverExpiredLeases(f.ctx, due.Add(sessionwake.WakeLeaseTTL+time.Second))
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	taken, err := f.wake.ClaimDue(f.ctx, "worker-2", due.Add(sessionwake.WakeLeaseTTL+time.Second), 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, taken, 1, "the expired lease's row goes to the next claimant")
	require.Equal(t, "worker-2", taken[0].LeaseOwner.String)
}

// SCHED-1/SCHED-2 under real concurrency: N schedulers claim and fire the
// same due row at once; exactly one occurrence is produced. SQLite's single
// writer connection serializes the writes, so each CAS has a single winner.
func TestWakeScheduleStore_ConcurrentClaimAndFireIsExactlyOnce(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	due := f.base.Add(time.Minute)
	row := f.create(sessionwake.WakeKindLoop, due, nil)

	const workers = 8
	var wg sync.WaitGroup
	var fired atomic.Int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			owner := "worker-" + strconv.Itoa(i)
			claimed, err := f.wake.ClaimDue(f.ctx, owner, due, 10, sessionwake.WakeLeaseTTL)
			if err != nil {
				return
			}
			for _, c := range claimed {
				fire, err := f.wake.FireOccurrence(f.ctx, c.ID, owner, due)
				if err == nil && fire.Fired {
					fired.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()

	require.EqualValues(t, 1, fired.Load(), "exactly one worker wins the occurrence")
	require.EqualValues(t, 1, f.noticeCount())
	got, err := f.get(row.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, got.Occurrence)
}

// Loop cadence is computed from the SCHEDULED time: t0, t0+300, t0+600;
// max_runs=3 finishes the schedule after the third fire.
func TestWakeScheduleStore_LoopOrderAndMaxRuns(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	start := f.base.Add(time.Minute)
	row := f.create(sessionwake.WakeKindLoop, start, func(p *sessionwake.CreateWakeScheduleParams) { p.MaxRuns = 3 })

	now := start
	for i := 1; i <= 3; i++ {
		claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", now, 10, sessionwake.WakeLeaseTTL)
		require.NoError(t, err)
		require.Len(t, claimed, 1, "fire %d", i)
		fire, err := f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", now)
		require.NoError(t, err)
		require.True(t, fire.Fired)
		if i < 3 {
			require.False(t, fire.Done)
			require.Equal(t, start.Add(time.Duration(i)*300*time.Second).Unix(), fire.NextRun.Unix())
		} else {
			require.True(t, fire.Done, "max_runs=3 finishes after the third fire")
			require.Nil(t, fire.NextRun)
		}
		now = now.Add(300 * time.Second)
	}
	got, err := f.get(row.ID)
	require.NoError(t, err)
	require.Equal(t, "done", got.State)
	require.EqualValues(t, 2, got.Occurrence, "the finishing third fire does not advance the counter")
	require.EqualValues(t, 3, f.noticeCount())
}

// until_at: when the NEXT boundary would cross until, the loop finishes
// after firing the in-horizon occurrence.
func TestWakeScheduleStore_LoopUntilFinishes(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	start := f.base.Add(time.Minute)
	until := start.Add(400 * time.Second) // after fire 1, before boundary 2
	row := f.create(sessionwake.WakeKindLoop, start, func(p *sessionwake.CreateWakeScheduleParams) { p.Until = &until })

	// Fire 1 advances (next=start+300 is still inside until=start+400);
	// fire 2 finishes because the NEXT boundary (start+600) crosses until.
	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", start, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	fire, err := f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", start)
	require.NoError(t, err)
	require.True(t, fire.Fired)
	require.False(t, fire.Done, "the next boundary (start+300) is inside until (start+400)")

	claimed, err = f.wake.ClaimDue(f.ctx, "worker-1", *fire.NextRun, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	fire, err = f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", *fire.NextRun)
	require.NoError(t, err)
	require.True(t, fire.Fired)
	require.True(t, fire.Done, "the next boundary (start+600) crosses until (start+400)")

	got, err := f.get(row.ID)
	require.NoError(t, err)
	require.Equal(t, "done", got.State)
}

// until_at expiry: a fire attempt after now has passed until finishes the
// loop silently, with no wake notice.
func TestWakeScheduleStore_LoopPastUntilFinishesSilently(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	start := f.base.Add(time.Minute)
	until := start.Add(600 * time.Second)
	row := f.create(sessionwake.WakeKindLoop, start, func(p *sessionwake.CreateWakeScheduleParams) { p.Until = &until })

	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", start, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	fire, err := f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", start)
	require.NoError(t, err)
	require.True(t, fire.Fired)
	require.False(t, fire.Done)
	require.NotNil(t, fire.NextRun)
	require.Equal(t, 1, f.noticeCount(), "the in-horizon occurrence fires with a notice")

	expired := until.Add(time.Second)
	claimed, err = f.wake.ClaimDue(f.ctx, "worker-1", expired, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	fire, err = f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", expired)
	require.NoError(t, err)
	require.False(t, fire.Fired)
	require.True(t, fire.Done)
	require.Nil(t, fire.NextRun)
	require.Equal(t, 1, f.noticeCount(), "the expired occurrence enqueues no notice")

	got, err := f.get(row.ID)
	require.NoError(t, err)
	require.Equal(t, "done", got.State)
}

// SCHED-3: a long downtime skips the missed intervals -- exactly one
// immediate firing, and the next deadline is the first grid boundary after
// now, computed from the scheduled time.
func TestWakeScheduleStore_LoopSkipsMissedIntervals(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	start := f.base.Add(time.Minute)
	row := f.create(sessionwake.WakeKindLoop, start, nil)

	after := start.Add(30000 * time.Second) // 100 intervals missed
	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", after, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	fire, err := f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", after)
	require.NoError(t, err)
	require.True(t, fire.Fired)
	require.False(t, fire.Done)
	// First grid boundary strictly after `after`, counted from `start`.
	skipped := int64(30000/300) + 1
	require.Equal(t, start.Add(time.Duration(skipped)*300*time.Second).Unix(), fire.NextRun.Unix())

	nothing, err := f.wake.ClaimDue(f.ctx, "worker-1", after, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Empty(t, nothing, "no catch-up: one firing per downtime, then the grid")

	next, err := f.wake.NextDue(f.ctx)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, fire.NextRun.Unix(), next.Unix())
}

// SCHED-5: cancel is idempotent for the owner, refused for a foreign
// session, and never resurrects a cancelled schedule.
func TestWakeScheduleStore_CancelIdempotentAndOwned(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	due := f.base.Add(time.Minute)
	row := f.create(sessionwake.WakeKindOnce, due, nil)

	require.NoError(t, f.wake.CancelSchedule(f.ctx, wakeTestOwner, row.ID, f.base))
	require.NoError(t, f.wake.CancelSchedule(f.ctx, wakeTestOwner, row.ID, f.base), "second cancel is a no-op")
	require.ErrorIs(t, f.wake.CancelSchedule(f.ctx, "other-session", row.ID, f.base), sessionwake.ErrWakeScheduleNotOwned)

	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", due, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Empty(t, claimed, "a cancelled schedule is never claimed")
	fire, err := f.wake.FireOccurrence(f.ctx, row.ID, "worker-1", due)
	require.NoError(t, err)
	require.False(t, fire.Fired)

	got, err := f.get(row.ID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", got.State)
	require.EqualValues(t, 0, f.noticeCount())
}

// sessionwake.CancelScheduleReport answers from the CAS itself: true only for the call
// that moved an active row, false for a schedule that already fired or was
// cancelled between the caller's look and the cancel (SCHED-5).
func TestWakeScheduleStore_CancelReportIsTheCAS(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	due := f.base.Add(time.Minute)
	fired := f.create(sessionwake.WakeKindOnce, due, nil)
	live := f.create(sessionwake.WakeKindOnce, f.base.Add(time.Hour), nil)

	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", due, 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	fire, err := f.wake.FireOccurrence(f.ctx, fired.ID, "worker-1", due)
	require.NoError(t, err)
	require.True(t, fire.Fired)

	cancelled, err := f.wake.CancelScheduleReport(f.ctx, wakeTestOwner, fired.ID, due)
	require.NoError(t, err)
	require.False(t, cancelled, "a schedule that already fired is not 'cancelled' by this call")

	cancelled, err = f.wake.CancelScheduleReport(f.ctx, wakeTestOwner, live.ID, due)
	require.NoError(t, err)
	require.True(t, cancelled)
	cancelled, err = f.wake.CancelScheduleReport(f.ctx, wakeTestOwner, live.ID, due)
	require.NoError(t, err)
	require.False(t, cancelled, "the second cancel moves nothing")

	_, err = f.wake.CancelScheduleReport(f.ctx, "other-session", live.ID, due)
	require.ErrorIs(t, err, sessionwake.ErrWakeScheduleNotOwned)
	cancelled, err = f.wake.CancelScheduleReport(f.ctx, wakeTestOwner, "wake_missing", due)
	require.NoError(t, err)
	require.False(t, cancelled)
}

// Cancel of an unknown id is a no-op, and ClaimDue honours its limit.
func TestWakeScheduleStore_CancelUnknownAndClaimLimit(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	require.NoError(t, f.wake.CancelSchedule(f.ctx, wakeTestOwner, "wake_missing", f.base))

	f.create(sessionwake.WakeKindOnce, f.base.Add(time.Minute), nil)
	f.create(sessionwake.WakeKindOnce, f.base.Add(2*time.Minute), nil)
	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", f.base.Add(time.Hour), 1, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1, "the claim honours its limit")
	claimed, err = f.wake.ClaimDue(f.ctx, "worker-2", f.base.Add(time.Hour), 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1, "the second claimant gets the disjoint remainder")
}

// The owner FK cascades: deleting the session deletes its schedules.
func TestWakeScheduleStore_SessionDeleteCascades(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	row := f.create(sessionwake.WakeKindLoop, f.base.Add(time.Minute), nil)

	require.NoError(t, f.q.DeleteSession(f.ctx, wakeTestOwner))
	_, err := f.get(row.ID)
	require.ErrorIs(t, err, sql.ErrNoRows, "the schedule is gone with its session")
}

// `sessions reset` cancels every ACTIVE schedule of the owner in the reset
// transaction; done/cancelled history stays, like the voided ledger rows.
func TestWakeScheduleStore_ResetCancelsActive(t *testing.T) {
	t.Parallel()
	f := newWakeFx(t)
	active := f.create(sessionwake.WakeKindLoop, f.base.Add(10*time.Minute), nil)
	done := f.create(sessionwake.WakeKindOnce, f.base.Add(2*time.Minute), nil)
	fire, err := f.wake.FireOccurrence(f.ctx, done.ID, "", f.base.Add(2*time.Minute))
	require.NoError(t, err)
	require.False(t, fire.Fired, "firing without a lease is a no-op; finish the row via claim+fire")

	claimed, err := f.wake.ClaimDue(f.ctx, "worker-1", f.base.Add(2*time.Minute), 10, sessionwake.WakeLeaseTTL)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	_, err = f.wake.FireOccurrence(f.ctx, done.ID, "worker-1", f.base.Add(2*time.Minute))
	require.NoError(t, err)

	// `sessions reset` is the batch reset in the final world: it cancels
	// every ACTIVE wake schedule of the owner inside the reset transaction.
	out, err := session.NewBatchStore(f.sqlDB).BatchResetOwnerHistory(f.ctx, f.messages, wakeTestOwner)
	require.NoError(t, err)
	require.EqualValues(t, 1, out.SchedulesCancelled, "only the active one")

	got, err := f.get(active.ID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", got.State)
	got, err = f.get(done.ID)
	require.NoError(t, err)
	require.Equal(t, "done", got.State, "history is not resurrected or deleted by a reset")
}

// The migration re-runs cleanly on a DB that already has data (goose is
// idempotent), and the schema survives the reopen.
func TestWakeScheduleMigration_IdempotentOnExistingData(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	ctx := context.Background()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	q := db.New(conn)
	require.NoError(t, seedSession(ctx, q, "wake-mig"))
	require.NoError(t, conn.Close())
	require.NoError(t, db.Release(dataDir))

	conn, err = db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })
	q = db.New(conn)
	var count int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM wake_schedules`).Scan(&count))
	row, err := q.GetSessionByID(ctx, "wake-mig")
	require.NoError(t, err)
	require.Equal(t, "wake-mig", row.ID)
}
